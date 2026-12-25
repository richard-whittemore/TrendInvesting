package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// TestASpentListedWithholdIsCarriedIntoTheNextFreshRunsApproval: a Halted
// incident's sale back to 98% withheld beside a sell IBKR lists (ADR 0019,
// note of 2026-12-25, rule 1) spends the incident's one attempt (rule 2),
// and the attempt stays spent into a fresh run (rule 3). The run journals the withhold; the restart check reads the attempt from that
// log (restart.ReadEndState), the approval it proposes states it spent, and
// the fresh run started on that approval, with the listing cleared and the
// account still above 98%, plans and releases no sale for the incident.
func TestASpentListedWithholdIsCarriedIntoTheNextFreshRunsApproval(t *testing.T) {
	const incident = "engine-state:joint:1"
	dir := t.TempDir()
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})
	if err != nil {
		t.Fatal(err)
	}
	halted := event.Envelope{ID: incident, Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion, Payload: raw}
	// firstApproval crafts run 1, ended in the Halted incident, in dir and
	// writes the approval of the fresh run after it, the attempt unspent.
	firstApproval := func(dir string) string {
		t.Helper()
		previous := craftedLog(t, filepath.Join(dir, "run-1.log"), comp, halted)
		approval, err := json.Marshal(event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: previous.FinalRecordHash,
			ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
			Boost:           event.BoostStateInForce{Latched: new(false)},
			IncidentInForce: &event.IncidentInForce{IncidentID: incident, State: event.EngineStateHalted, SaleAttempted: new(false)},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "approval.json")
		if err := os.WriteFile(path, approval, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// run feeds one boosted session, its broker snapshot listing listed,
	// to a run started on approvalPath, and returns its log.
	run := func(dir, name, approvalPath, asOf string, session int, held int64, listed []event.BrokerOrder) journal.Recovery {
		t.Helper()
		opts := boostOptions(t, dir)
		opts.logPath, opts.outPath, opts.asOf = filepath.Join(dir, name+".log"), filepath.Join(dir, name+".journal"), asOf
		opts.approvalPath = approvalPath
		stop := startEngine(t, opts)
		feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 3)
		// Boosted by hand: 15 shares at about 400 against 4,000 of net
		// liquidation; one share is below 98%.
		feed.held, feed.cash = held, 4000-float64(float64(held)*boostClose(3))
		feed.beforeClose = func(i int) {
			at, price := boostSession(i), boostClose(i)
			netLiq := feed.cash + float64(float64(feed.held)*price)
			feed.send(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, fmt.Sprintf("broker:%d", i), at, event.BrokerSnapshotPayload{
				AccountID: feed.account, AsOf: at, MarketOpen: true, NetLiquidation: netLiq, ExcessLiquidity: netLiq - float64(0.25*float64(float64(feed.held)*price)),
				Positions:  []event.BrokerPosition{{InstrumentID: "SPY", Quantity: feed.held, Mark: price, MarkSet: true}},
				OpenOrders: listed,
			})
		}
		feed.sessions(session, session+1)
		_ = feed.client.Close()
		if err := stop(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return recoverFile(t, opts.logPath)
	}
	// sales counts the log's incident sales planned, its releases, and its
	// withholds for reason.
	sales := func(log journal.Recovery, reason string) (planned, released, withheld int) {
		t.Helper()
		for _, e := range log.Entries {
			if e.Kind != journal.KindDecision {
				continue
			}
			switch e.Envelope.Type {
			case event.OrderPlannedEventType:
				var p event.OrderPlannedPayload
				if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
					t.Fatal(err)
				}
				if p.Sale.Kind == event.SaleKindIncident {
					planned++
				}
			case event.OrderReleasedEventType:
				released++
			case event.SaleWithheldEventType:
				var p event.SaleWithheldPayload
				if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
					t.Fatal(err)
				}
				if p.Reason == reason && p.Tag == incident {
					withheld++
				}
			}
		}
		return planned, released, withheld
	}

	approvalPath := firstApproval(dir)
	listing := []event.BrokerOrder{{BrokerOrderID: "ib-9", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 1}}
	second := run(dir, "run-2", approvalPath, laterAsOf, 3, 15, listing)
	if planned, released, withheld := sales(second, event.SaleWithheldUnknownWorkingSell); planned != 0 || released != 0 || withheld != 1 {
		t.Fatalf("beside the listing: %d planned, %d released, %d withheld as unknown-working-sell; want one withhold alone", planned, released, withheld)
	}

	end, err := restart.ReadEndState(second.Entries, "joint", "run-2.log")
	if err != nil {
		t.Fatal(err)
	}
	if end.IncidentID != incident || !end.SaleAttempted {
		t.Fatalf("end state: incident %q attempted %v, want %s spent", end.IncidentID, end.SaleAttempted, incident)
	}
	proposed, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-2.log", PreviousLogFinalHash: second.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 18, 13, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if in := proposed.IncidentInForce; in == nil || in.IncidentID != incident || in.SaleAttempted == nil || !*in.SaleAttempted {
		t.Fatalf("proposed approval's incident %+v, want %s with its sale attempted", in, incident)
	}
	third := run(dir, "run-3", writeJSON(t, "approval-3.json", proposed), boostSession(4).Format(time.RFC3339), 4, 15, []event.BrokerOrder{})
	if planned, released, _ := sales(third, ""); planned != 0 || released != 0 {
		t.Errorf("the fresh run with the listing cleared: %d incident sale(s) planned, %d order(s) released, want none", planned, released)
	}

	// Matched control: run 2 holds one share, below 98%, and lists nothing,
	// so it sells nothing and the attempt stays unspent; the
	// approval read from that log states it not attempted, and the same run
	// 3 sells. An approval stating run 2's spent attempt unspent is refused
	// (the log records an attempt), so the control is built from its own log.
	controlDir := t.TempDir()
	controlSecond := run(controlDir, "control-2", firstApproval(controlDir), laterAsOf, 3, 1, []event.BrokerOrder{})
	if planned, released, withheld := sales(controlSecond, event.SaleWithheldUnknownWorkingSell); planned != 0 || released != 0 || withheld != 0 {
		t.Fatalf("control run 2: %d planned, %d released, %d withheld as unknown-working-sell; want none", planned, released, withheld)
	}
	controlEnd, err := restart.ReadEndState(controlSecond.Entries, "joint", "control-2.log")
	if err != nil {
		t.Fatal(err)
	}
	if controlEnd.IncidentID != incident || controlEnd.SaleAttempted {
		t.Fatalf("control end state: incident %q attempted %v, want %s unspent", controlEnd.IncidentID, controlEnd.SaleAttempted, incident)
	}
	controlApproval, err := restart.ProposeApproval(controlEnd, restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "control-2.log", PreviousLogFinalHash: controlSecond.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 18, 13, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	controlThird := run(controlDir, "control-3", writeJSON(t, "control-approval-3.json", controlApproval), boostSession(4).Format(time.RFC3339), 4, 15, []event.BrokerOrder{})
	if planned, released, _ := sales(controlThird, ""); planned != 1 || released != 1 {
		t.Errorf("control run 3: %d incident sale(s) planned, %d order(s) released, want one of each, so the check above can fail", planned, released)
	}
}
