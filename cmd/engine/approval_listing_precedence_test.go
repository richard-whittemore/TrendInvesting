package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestApprovalListingAndStopPrecedence checks that a new approval is refused
// by a durable stop first (docs/manual/restart.md, "When the engine refuses a
// broker snapshot or reconciliation"), and otherwise by an unidentified
// listing after the sale's release (same page, "A listing that could name the
// sale"; internal/restart.CheckSaleAttempt), on every start. Histories with
// neither start normally.
func TestApprovalListingAndStopPrecedence(t *testing.T) {
	const (
		listing = "state.log cannot be read back: broker snapshot broker:partial may list order(s) joint-sale-1"
		stop    = "state.log: the run stopped for a person at " + event.BrokerSnapshotEventType + " broker:stop: invalid broker snapshot payload: open order 1: instrument id is required"
	)
	for _, history := range []struct {
		name                      string
		partial, retired, stopped bool
		want                      string
	}{
		{name: "released"},
		{name: "retired", retired: true},
		{name: "stopped", stopped: true, want: stop},
		{name: "listed", partial: true, want: listing},
		{name: "accepted", partial: true, retired: true, want: listing},
		{name: "combined", partial: true, stopped: true, want: stop},
		{name: "combined after retirement", partial: true, retired: true, stopped: true, want: stop},
	} {
		for _, start := range []string{"fresh", "pending resume", "fresh after cut"} {
			t.Run(history.name+"/"+start, func(t *testing.T) {
				state := approvalListingLog(t, history.partial, history.retired, history.stopped)
				dir := filepath.Dir(state)
				opts := boostOptions(t, dir)
				opts.asOf = laterAsOf
				previous := state
				if start != "fresh" {
					cut := configurationOnlyLog(t, dir, "cut.log", laterAsOf, time.Now().Add(time.Hour))
					if start == "pending resume" {
						opts.resumePath = cut
					} else {
						previous, opts.asOf = cut, boostSession(4).Format(time.RFC3339)
					}
				}
				in := &event.IncidentInForce{
					IncidentID: "engine-state:joint:1", State: event.EngineStateHalted,
					SaleAttempted: new(!history.retired), SaleClientOrderID: "joint-sale-1",
				}
				if history.retired {
					in.SaleClientOrderID, in.SaleRetiredAttempts = "", 1
				}
				approval := event.OperatorRunApprovedPayload{
					AccountID: "joint", PreviousLog: filepath.Base(previous), PreviousLogFinalHash: recoverFile(t, previous).FinalRecordHash,
					ApprovedBy: "owner", ApprovedAt: boostSession(2),
					Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: in,
				}
				opts.approvalPath = writeJSON(t, "approval.json", approval)
				if history.want == "" {
					if err := startEngine(t, opts)(); err != nil {
						t.Fatal(err)
					}
					entries := recoverFile(t, opts.logPath).Entries
					if len(entries) < 2 || entries[1].Kind != journal.KindInput || entries[1].Envelope.Type != event.OperatorRunApprovedEventType {
						t.Fatal("the start did not record its approval as the second input")
					}
					return
				}

				// The instance lock survives every run, including a refused start.
				writeFile(t, instanceLockPath(opts.logPath), "")
				files := func() []string {
					entries, err := os.ReadDir(dir)
					if err != nil {
						t.Fatal(err)
					}
					var names []string
					for _, entry := range entries {
						names = append(names, entry.Name())
					}
					return names
				}
				before := files()
				logs := map[string][]byte{}
				for _, name := range []string{"state.log", "cut.log"} {
					if raw, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
						logs[name] = raw
					} else if !os.IsNotExist(err) {
						t.Fatal(err)
					}
				}
				refusedStart(t, opts, history.want)
				for name, raw := range logs {
					if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !slices.Equal(got, raw) {
						t.Errorf("refused start changed %s (read error %v)", name, err)
					}
				}
				if after := files(); !slices.Equal(before, after) {
					t.Errorf("refused start changed the log directory from %v to %v", before, after)
				}
				if opts.resumePath != "" && len(recoverFile(t, opts.resumePath).Entries) != 1 {
					t.Error("refused resume changed the configuration-only log")
				}
			})
		}
	}
}

// approvalListingLog records a halted account's released sale and the
// subsequent inputs, each snapshot and retirement in its own group. Only
// the refused snapshot has a refusal decision (ADR 0027).
func approvalListingLog(t *testing.T, partial, retired, stopped bool) string {
	t.Helper()
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	encode := func(p any) json.RawMessage {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	const incident, client = "engine-state:joint:1", "joint-sale-1"
	halt := event.Envelope{ID: incident, Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encode(event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	plan := event.Envelope{ID: "order-planned:" + client, Type: event.OrderPlannedEventType, SchemaVersion: event.OrderPlannedSafetyVersion,
		Payload: encode(event.OrderPlannedPayload{AccountID: "joint", Tag: incident, ClientOrderID: client, InstrumentID: "SPY",
			Side: event.OrderSideSell, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, Quantity: 5, LimitPrice: 90,
			NetLiquidation: 4000, HeldQuantity: 5, ReferencePrice: 90, PriceBand: 0.05,
			Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 5, WithinHolding: 5, NeverBelow: 5}})}
	release := event.Envelope{ID: "order-released:" + client, Type: event.OrderReleasedEventType, SchemaVersion: event.OrderReleasedSchemaVersion,
		Payload: encode(event.OrderReleasedPayload{AccountID: "joint", PlanID: plan.ID, Tag: incident, ClientOrderID: client, InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90, Mode: event.TradingModePaper, Send: true,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 90, OrdersInDecision: 1}})}
	log := craftedLog(t, filepath.Join(t.TempDir(), "sale.log"), comp, halt, plan, release)
	inputs := []string{comp.configEnvelope.ID, "session:1"}
	add := func(id, typ string, version uint32, at time.Time, payload any) {
		inputs = append(inputs, id)
		raw := encode(payload)
		log.Entries = append(log.Entries, journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{
			ID: id, Type: typ, SchemaVersion: version, EnvelopeVersion: event.CurrentEnvelopeVersion,
			EventTime: at, RecordedAt: at, Sequence: uint64(len(inputs)), Source: "test",
			StrategyVersion: comp.strategyVersion, ConfigurationHash: comp.configurationHash,
			Payload: raw, PayloadHash: event.HashPayload(raw),
		}})
	}
	at := boostSession(1)
	snapshot := event.BrokerSnapshotPayload{
		AccountID: "joint", AsOf: at.Add(time.Minute), NetLiquidation: 4000, ExcessLiquidity: 3000,
		Positions: []event.BrokerPosition{{InstrumentID: "SPY", Quantity: 5, Mark: 90, MarkSet: true}},
		OpenOrders: []event.BrokerOrder{{BrokerOrderID: "7", InstrumentID: "SPY", Side: event.OrderSideSell,
			Status: event.BrokerOrderWorking, RemainingQuantity: 5}},
	}
	if partial {
		if err := snapshot.ValidateSchema(event.BrokerSnapshotSchemaVersion); err != nil {
			t.Fatal(err)
		}
		add("broker:partial", event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, snapshot.AsOf, snapshot)
	}
	if retired {
		when := at.Add(2 * time.Minute)
		add("retire:sale", event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, when, event.OrderRetiredPayload{
			AccountID: "joint", ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
			Reason: event.OrderRetiredSessionOver, Detail: "session ended before send", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: when,
		})
	}
	if stopped {
		snapshot.AsOf = at.Add(3 * time.Minute)
		snapshot.OpenOrders[0].ClientOrderID, snapshot.OpenOrders[0].InstrumentID = client, ""
		err := snapshot.ValidateSchema(event.BrokerSnapshotSchemaVersion)
		if err == nil {
			t.Fatal("snapshot without an instrument passed validation")
		}
		add("broker:stop", event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, snapshot.AsOf, snapshot)
		mark := log.Entries[len(log.Entries)-1].Envelope
		mark.CausationID, mark.ID = mark.ID, "input-refused:"+mark.ID
		mark.Type, mark.SchemaVersion, mark.Sequence = event.InputRefusedEventType, event.InputRefusedSchemaVersion, 4
		mark.Payload = encode(event.InputRefusedPayload{InputID: mark.CausationID, InputType: event.BrokerSnapshotEventType, Reason: err.Error()})
		mark.PayloadHash = event.HashPayload(mark.Payload)
		log.Entries = append(log.Entries, journal.Entry{Kind: journal.KindDecision, Envelope: mark})
	}
	path := rewriteLog(t, "state.log", log, log.Header, nil, nil)
	var got []string
	for _, entry := range recoverFile(t, path).Entries {
		if entry.Kind == journal.KindInput {
			got = append(got, entry.Envelope.ID)
			if entry.Envelope.Sequence != uint64(len(got)) {
				t.Fatalf("input %s has sequence %d, want %d", entry.Envelope.ID, entry.Envelope.Sequence, len(got))
			}
		}
	}
	if !slices.Equal(got, inputs) {
		t.Fatalf("recovered inputs %v, want %v", got, inputs)
	}
	return path
}
