package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// The tests in this file pin, at the command level, that a refusal mark
// (strategy.input.refused, either version) recorded as a journal input marks
// nothing, so `operator approve -log` writes no approval from any log that
// holds one: Boost or IRA, with or without a stated book, wherever the mark
// stands and whatever input it names (docs/manual/restart.md, "A refusal mark
// recorded as an input"; ADR 0019, amended 2026-10-15; ADR 0026, point 5;
// ADR 0027, note of 2026-12-17; fail closed, AGENTS.md). A lone mark and the
// helper-level grid are pinned in refused_observation_test.go; these add the
// shape that matters most, a Boost log whose incident sale was retired.

// bRetSale is a Boost (joint) incident's halt, its one sale back to 98% and
// the sale's release, never sent (ADR 0019).
func bRetSale(t *testing.T) []event.Envelope {
	t.Helper()
	halted := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	sale := event.Envelope{ID: "order-planned:joint-sale-1", Type: event.OrderPlannedEventType, SchemaVersion: event.OrderPlannedSafetyVersion,
		Payload: encoded(t, event.OrderPlannedPayload{AccountID: "joint", Tag: halted.ID, ClientOrderID: "joint-sale-1", InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, NetLiquidation: 4000, HeldQuantity: 5, ReferencePrice: 90, PriceBand: 0.05,
			Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 5, WithinHolding: 5, NeverBelow: 5}})}
	released := event.Envelope{ID: "order-released:joint-sale-1", Type: event.OrderReleasedEventType, SchemaVersion: event.OrderReleasedSchemaVersion,
		Payload: encoded(t, event.OrderReleasedPayload{AccountID: "joint", PlanID: sale.ID, Tag: halted.ID, ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell,
			Quantity: 5, LimitPrice: 90, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 90, OrdersInDecision: 1}})}
	return []event.Envelope{halted, sale, released}
}

// bRetRetirement is the owner's retirement of the never-sent sale.
func bRetRetirement() event.OrderRetiredPayload {
	return event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell,
		Quantity: 5, LimitPrice: 90, Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended before the adapter sent it",
		RetiredBy: "owner", RetiredAt: time.Date(2026, time.October, 16, 21, 0, 0, 0, time.UTC)}
}

// bRetRetired is the retirement recorded as an input.
func bRetRetired(t *testing.T) event.Envelope {
	t.Helper()
	return event.Envelope{ID: "retired:joint-sale-1", Type: event.OrderRetiredEventType, SchemaVersion: event.OrderRetiredSchemaVersion, Payload: encoded(t, bRetRetirement())}
}

// markAsInput is a refusal mark of in at version, its payload keys as given
// by idKey, which the log then records as an input of its own.
func markAsInput(t *testing.T, in event.Envelope, version uint32, idKey string) event.Envelope {
	t.Helper()
	m := refusalMark(t, in, version)
	if idKey != "input_id" {
		var p map[string]string
		if err := json.Unmarshal(m.Payload, &p); err != nil {
			t.Fatal(err)
		}
		p[idKey] = p["input_id"]
		delete(p, "input_id")
		m.Payload = encoded(t, p)
	}
	return m
}

// refusesAsMarkAsInput runs approve on path and wants the mark-as-input
// refusal naming markID, with nothing written: the -out folder stays empty
// (no approval, no .operator-*.partial), stdout is empty and the log's bytes
// are unchanged (fail closed, AGENTS.md).
func refusesAsMarkAsInput(t *testing.T, path, markID string, extra ...string) {
	t.Helper()
	held, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	args := append([]string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", filepath.Join(outDir, "approval.json"), "-at", at}, extra...)
	said, err := invoke(t, args...)
	if err == nil {
		t.Fatalf("approved from a log holding a mark recorded as an input; printed %q", said)
	}
	for _, want := range []string{"no approval is written from " + filepath.Base(path), "strategy.input.refused record " + markID, "it is recorded as an input, not a decision", "Stop for a person"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not contain %q", err, want)
		}
	}
	if said != "" {
		t.Errorf("printed %q, want nothing", said)
	}
	if entries, _ := os.ReadDir(outDir); len(entries) != 0 {
		t.Errorf("the -out folder holds %d files after the refusal, want none", len(entries))
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, held) {
		t.Error("the refusal changed the log's bytes")
	}
}

var bookArgs = map[string][]string{"with_book": {"-positions", "SPY=5", "-cash", "100", "-currency", "USD"}, "without_book": nil}

// TestApproveWritesNothingFromABoostLogWithAMarkRecordedAsAnInput: a Boost
// log whose incident sale was released, never sent, and retired, and which
// then holds a refusal mark recorded as an input, is refused whatever the
// mark's place, key case or version, and whether or not the book is stated,
// as is a log that ended Normal with such a mark (docs/manual/restart.md, "A
// refusal mark recorded as an input"). Left unchecked, the mark could be
// taken to refuse the retirement, or not, and free the incident's one sale
// (ADR 0019, amended 2026-10-15).
func TestApproveWritesNothingFromABoostLogWithAMarkRecordedAsAnInput(t *testing.T) {
	retired := bRetRetired(t)
	session := event.Envelope{ID: "session:2", Type: event.SessionClosedEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
	shapes := map[string]struct {
		decisions, inputs []event.Envelope
	}{
		"mark names the retirement":      {bRetSale(t), []event.Envelope{retired, markAsInput(t, retired, event.InputRefusedSchemaVersion, "input_id")}},
		"mark before the retirement":     {bRetSale(t), []event.Envelope{markAsInput(t, retired, event.InputRefusedSchemaVersion, "input_id"), retired}},
		"Input_ID cased":                 {bRetSale(t), []event.Envelope{retired, markAsInput(t, retired, event.InputRefusedSchemaVersion, "Input_ID")}},
		"processing-failure mark":        {bRetSale(t), []event.Envelope{retired, markAsInput(t, retired, event.InputProcessingFailedVersion, "input_id")}},
		"ends Normal, names its session": {nil, []event.Envelope{session, markAsInput(t, session, event.InputRefusedSchemaVersion, "input_id")}},
	}
	for name, shape := range shapes {
		for book, extra := range bookArgs {
			t.Run(name+"/"+book, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "run-1.log")
				previousLogThen(t, path, "boost/1.6.0+test", derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), shape.inputs, shape.decisions...)
				var markID string
				for _, in := range shape.inputs {
					if in.Type == event.InputRefusedEventType {
						markID = in.ID
					}
				}
				refusesAsMarkAsInput(t, path, markID, extra...)
			})
		}
	}
}

// TestApproveRefusesAMarkRecordedAsAnInputBeforeSettlementsOrFlags: the mark
// is read before the adapter's never-sent settlements and before
// -sale-attempted or -clear-incident are applied, so a missing settlements
// file is never asked for, and a valid settlement of the B-ret sale's
// release, the one input that would otherwise state the sale not attempted,
// writes no approval either (docs/manual/restart.md, "A refusal mark recorded
// as an input"; ADR 0019, amended 2026-10-17, reading 4; fail closed,
// AGENTS.md). The settlement's log holds the release with no retirement yet,
// so without its mark the same settlement writes an approval stating the
// sale not attempted (the control).
func TestApproveRefusesAMarkRecordedAsAnInputBeforeSettlementsOrFlags(t *testing.T) {
	retired := bRetRetired(t)
	mark := markAsInput(t, retired, event.InputRefusedSchemaVersion, "input_id")
	dir := t.TempDir()
	path := filepath.Join(dir, "run-1.log")
	previousLogThen(t, path, "boost/1.6.0+test", derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), []event.Envelope{retired, mark}, bRetSale(t)...)
	settlement := event.NeverSentSettlement{Log: "run-1.log", Run: "configuration@2026-10-16T20:00:00Z", InputID: "session:1", Evidence: event.NeverSentUnmarked, Retirement: bRetRetirement()}
	settled := filepath.Join(t.TempDir(), "pending.json.never-sent")
	if err := os.WriteFile(settled, append(encoded(t, settlement), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	book := bookArgs["with_book"]
	for name, extra := range map[string][]string{
		"a missing settlements file": append([]string{"-never-sent", filepath.Join(dir, "absent.never-sent")}, book...),
		"-sale-attempted":            append([]string{"-sale-attempted"}, book...),
		"-clear-incident":            append([]string{"-clear-incident", "engine-state:joint:1"}, book...),
	} {
		t.Run(name, func(t *testing.T) { refusesAsMarkAsInput(t, path, mark.ID, extra...) })
	}
	// The release's own input is session:1; the misfiled mark names it.
	sessionMark := markAsInput(t, event.Envelope{ID: "session:1", Type: event.SessionClosedEventType}, event.InputRefusedSchemaVersion, "input_id")
	settledLog := func(inputs ...event.Envelope) string {
		path := filepath.Join(t.TempDir(), "run-1.log")
		previousLogThen(t, path, "boost/1.6.0+test", derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), inputs, bRetSale(t)...)
		return path
	}
	t.Run("a valid settlement of the sale's release", func(t *testing.T) {
		refusesAsMarkAsInput(t, settledLog(sessionMark), sessionMark.ID, append([]string{"-never-sent", settled}, book...)...)
	})
	t.Run("control: the same settlement with no mark frees the sale", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "approval.json")
		if _, err := invoke(t, append([]string{"approve", "-log", settledLog(), "-account", "joint", "-by", "owner", "-out", out, "-at", at, "-never-sent", settled}, book...)...); err != nil {
			t.Fatalf("approve without the mark: %v", err)
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		p, err := event.DecodeOperatorRunApproved(raw)
		if err != nil {
			t.Fatal(err)
		}
		if in := p.IncidentInForce; in == nil || in.SaleAttempted == nil || *in.SaleAttempted {
			t.Errorf("approval %+v, want the settlement to state the sale not attempted", p.IncidentInForce)
		}
	})
}

// TestApproveWritesNothingFromAnIRALogWithAMarkRecordedAsAnInput: an IRA
// (Momentum) log whose gate-marked colliding cancellation is recorded with
// its mark moved to an input of its own is refused the same way, with or
// without the book (docs/manual/restart.md, "A refusal mark recorded as an
// input"; ADR 0026, point 5).
func TestApproveWritesNothingFromAnIRALogWithAMarkRecordedAsAnInput(t *testing.T) {
	sale := event.OrderReleasedPayload{AccountID: "DUIRA", PlanID: "planned:1", Tag: "targets-decided:1", ClientOrderID: "tw-sale-1", InstrumentID: "SYN",
		Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100}}
	cancel := event.Envelope{ID: "cancel", Type: event.OrderLifecycleEventType, SchemaVersion: event.OrderLifecycleLimitVersion, Payload: encoded(t, event.LimitOrderLifecyclePayload{
		AccountID: "DUIRA", ClientOrderID: sale.ClientOrderID, OrderID: "order:11:7", InstrumentID: "SYN", Side: sale.Side, Status: event.OrderLifecycleStatusCanceled,
		Quantity: 20, LimitPrice: 95, OccurredAt: saleClock(1)})}
	mark := event.Envelope{ID: "input-refused:cancel", Type: event.InputRefusedEventType, SchemaVersion: event.InputRefusedSchemaVersion, CausationID: "cancel",
		Payload: encoded(t, event.InputRefusedPayload{InputID: "cancel", InputType: event.OrderLifecycleEventType, Reason: "venue order order:11:7 is one sell tw-sale-0 already carries"})}
	for book, extra := range bookArgs {
		t.Run(book, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "run-1.log")
			endedLog(t, path, event.TargetWeightStrategyMomentum, []event.Envelope{monthDecision(t, sale), releasedOrder(t, sale)}, cancel, mark)
			refusesAsMarkAsInput(t, path, mark.ID, extra...)
		})
	}
}

// TestAPlacedRetirementMarkLeavesTheSaleAttempted is the guard: a valid mark
// placed among its own input's decisions is no mark recorded as an input, so
// it does not refuse the log on these grounds. It refuses the retirement,
// and the approval the tool writes keeps the incident's sale attempted,
// never freed (ADR 0019, amended 2026-10-15; docs/manual/restart.md, "A
// refusal mark recorded as an input").
func TestAPlacedRetirementMarkLeavesTheSaleAttempted(t *testing.T) {
	retired := bRetRetired(t)
	mark := refusalMark(t, retired, event.InputRefusedSchemaVersion)
	path := filepath.Join(t.TempDir(), "run-1.log")
	previousLogThen(t, path, "boost/1.6.0+test", derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), nil, bRetSale(t)...)
	placeAfter(t, path, retired, mark)
	out := filepath.Join(t.TempDir(), "approval.json")
	said, err := invoke(t, append([]string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}, bookArgs["with_book"]...)...)
	if err != nil {
		if strings.Contains(err.Error(), "recorded as an input") {
			t.Fatalf("a placed mark was refused as one recorded as an input: %v", err)
		}
		t.Fatalf("approve: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	if in := p.IncidentInForce; in == nil || in.SaleAttempted == nil || !*in.SaleAttempted {
		t.Errorf("approval %+v (printed %q), want the incident's sale to stay attempted", p.IncidentInForce, said)
	}
}

// placeAfter appends to the log at path one group: input, then mark as its
// decision, stamped as previousLogThen stamps.
func placeAfter(t *testing.T, path string, input, mark event.Envelope) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := journal.RecoverLog(file)
	_ = file.Close()
	if err != nil {
		t.Fatal(err)
	}
	last := recovery.Entries[len(recovery.Entries)-1].Envelope
	stamp := func(e event.Envelope, sequence uint64) event.Envelope {
		e.EnvelopeVersion, e.EventTime, e.RecordedAt, e.Sequence = event.CurrentEnvelopeVersion, last.EventTime, last.RecordedAt, sequence
		e.Source, e.StrategyVersion, e.ConfigurationHash, e.PayloadHash = "engine", last.StrategyVersion, last.ConfigurationHash, event.HashPayload(e.Payload)
		return e
	}
	var groups [][]journal.Entry
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], e)
	}
	groups = append(groups, []journal.Entry{{Kind: journal.KindInput, Envelope: stamp(input, 4)}, {Kind: journal.KindDecision, Envelope: stamp(mark, 1)}})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeGroups(t, path, recovery.Header.ConfigurationHash, groups)
}
