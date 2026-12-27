package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

const at = "2026-10-17T14:30:05Z"

// invoke runs the tool with args and returns what it printed.
func invoke(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := run(args, &out)
	return out.String(), err
}

// inboxRecords returns the operator records in dir, decoded as the engine
// decodes them.
func inboxRecords(t *testing.T, dir string) []operator.Record {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []operator.Record
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		r, err := operator.Decode(raw)
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		if e.Name() != r.FileName() {
			t.Errorf("%s holds %s", e.Name(), r.FileName())
		}
		out = append(out, r)
	}
	return out
}

// TestTheKillSwitchIsRecordedInTheInbox: the tool records the owner's kill
// switch as an operator.kill-switch record the engine delivers before the
// adapter's next input (ADR 0026, point 3), says what it recorded, and
// leaves nothing else in the inbox.
func TestTheKillSwitchIsRecordedInTheInbox(t *testing.T) {
	inbox := t.TempDir()
	out, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "news before the open", "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	records := inboxRecords(t, inbox)
	if len(records) != 1 {
		t.Fatalf("the inbox holds %d records, want 1", len(records))
	}
	var p event.KillSwitchPayload
	if err := json.Unmarshal(records[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if !p.Engaged || p.AccountID != "joint" || p.Operator != "owner" || p.Detail != "news before the open" || p.AsOf.Format(time.RFC3339) != at {
		t.Errorf("recorded %+v", p)
	}
	for _, want := range []string{"recorded operator.kill-switch:joint:" + at, "engaged", records[0].FileName(), "before the adapter's next input"} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to say %q", out, want)
		}
	}

	if _, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "released", "-by", "owner", "-detail", "clear", "-at", "2026-10-17T15:00:00Z"); err != nil {
		t.Fatal(err)
	}
	records = inboxRecords(t, inbox)
	if err := json.Unmarshal(records[1].Payload, &p); err != nil || len(records) != 2 || p.Engaged {
		t.Errorf("the release: %+v %v", records, err)
	}
}

// TestTheClearanceIsRecordedInTheInbox: the tool records the owner's
// clearance of a rebalance in progress, naming its decision and every order
// of it not terminal (ADR 0026, point 5).
func TestTheClearanceIsRecordedInTheInbox(t *testing.T) {
	inbox := t.TempDir()
	out, err := invoke(t, "rebalance-cleared", "-inbox", inbox, "-account", "ira", "-decision", "targets-decided:ira:2026-09-30T20:00:00Z",
		"-orders", "ira-buy-2,ira-buy-1", "-by", "owner", "-detail", "cancelled at IBKR", "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	records := inboxRecords(t, inbox)
	var p event.RebalanceClearedPayload
	if err := json.Unmarshal(records[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.DecisionID != "targets-decided:ira:2026-09-30T20:00:00Z" || strings.Join(p.ClientOrderIDs, ",") != "ira-buy-1,ira-buy-2" {
		t.Errorf("recorded %+v", p)
	}
	if !strings.Contains(out, "recorded operator.rebalance.cleared:ira:"+at) {
		t.Errorf("printed %q", out)
	}
}

// TestTheAcknowledgementIsRecordedInTheInbox: the tool records the owner's
// acknowledgement of one alert, named by the key the alert states, as an
// operator.alert.acknowledged record the engine delivers before the
// adapter's next input, which stops the reporter repeating that alert (ADR
// 0019, amended 2026-09-24, "Alerting").
func TestTheAcknowledgementIsRecordedInTheInbox(t *testing.T) {
	inbox := t.TempDir()
	const key = "engine-state:halted:risk-limit-breached:||:2026-10-17T14:00:00Z@joint"
	out, err := invoke(t, "acknowledge", "-inbox", inbox, "-account", "joint", "-alert", key, "-by", "owner", "-detail", "seen; reconciling at IBKR", "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	records := inboxRecords(t, inbox)
	if len(records) != 1 || records[0].Type != event.AlertAcknowledgedEventType {
		t.Fatalf("the inbox holds %+v, want one acknowledgement", records)
	}
	var p event.AlertAcknowledgedPayload
	if err := json.Unmarshal(records[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.AccountID != "joint" || p.AlertKey != key || p.AcknowledgedBy != "owner" || p.Detail != "seen; reconciling at IBKR" || p.AcknowledgedAt.Format(time.RFC3339) != at {
		t.Errorf("recorded %+v", p)
	}
	for _, want := range []string{"recorded operator.alert.acknowledged:joint:" + at, "alert " + key, records[0].FileName(), "before the adapter's next input"} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to say %q", out, want)
		}
	}
}

// TestTheAcknowledgementKeyIsTrimmedAndNeedsNoDetail: a key pasted with
// surrounding whitespace or a trailing newline is recorded trimmed, and
// -detail is optional for this command.
func TestTheAcknowledgementKeyIsTrimmedAndNeedsNoDetail(t *testing.T) {
	inbox := t.TempDir()
	if _, err := invoke(t, "acknowledge", "-inbox", inbox, "-account", "joint", "-alert", "  key-1\n", "-by", "owner", "-at", at); err != nil {
		t.Fatal(err)
	}
	records := inboxRecords(t, inbox)
	var p event.AlertAcknowledgedPayload
	if len(records) != 1 || json.Unmarshal(records[0].Payload, &p) != nil || p.AlertKey != "key-1" || p.Detail != "" {
		t.Errorf("recorded %+v, want key-1 with no detail", records)
	}
	for _, key := range []string{"a\nb", "a\r\nb", "   ", "\n"} {
		if _, err := invoke(t, "acknowledge", "-inbox", t.TempDir(), "-account", "joint", "-alert", key, "-by", "owner", "-at", at); err == nil || !strings.Contains(err.Error(), "-alert") && !strings.Contains(err.Error(), "alert key is required") {
			t.Errorf("key %q: %v, want a refusal naming the alert key", key, err)
		}
	}
}

// TestAnInputTheToolCannotRecordIsRefused: every input is validated before
// anything is written, and a record is never overwritten, so a refusal
// leaves the inbox as it was.
func TestAnInputTheToolCannotRecordIsRefused(t *testing.T) {
	inbox := t.TempDir()
	kill := []string{"-inbox", inbox, "-account", "joint", "-by", "owner", "-detail", "x", "-at", at}
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no command":       {nil, "usage"},
		"an unknown one":   {[]string{"halt"}, "unknown command"},
		"a bad flag":       {[]string{"kill-switch", "-nope"}, "flag provided but not defined"},
		"no state":         {append([]string{"kill-switch"}, kill...), "-state"},
		"a state misnamed": {append([]string{"kill-switch", "-state", "on"}, kill...), "-state"},
		"no inbox":         {[]string{"kill-switch", "-state", "engaged", "-account", "joint", "-by", "owner", "-detail", "x"}, "-inbox"},
		"no inbox folder":  {[]string{"kill-switch", "-state", "engaged", "-inbox", filepath.Join(inbox, "absent"), "-account", "joint", "-by", "owner", "-detail", "x", "-at", at}, "absent"},
		"a bad time":       {append([]string{"kill-switch", "-state", "engaged"}, append(kill, "-at", "today")...), "-at"},
		"no operator":      {[]string{"kill-switch", "-state", "engaged", "-inbox", inbox, "-account", "joint", "-detail", "x", "-at", at}, "operator is required"},
		"no orders":        {[]string{"rebalance-cleared", "-inbox", inbox, "-account", "ira", "-decision", "d", "-by", "owner", "-detail", "x", "-at", at}, "client order ids"},
		"a repeated order": {[]string{"rebalance-cleared", "-inbox", inbox, "-account", "ira", "-decision", "d", "-orders", "a,a", "-by", "owner", "-detail", "x", "-at", at}, "ascending"},
		"no alert key":     {[]string{"acknowledge", "-inbox", inbox, "-account", "joint", "-by", "owner", "-at", at}, "alert key is required"},
		"no acknowledger":  {[]string{"acknowledge", "-inbox", inbox, "-account", "joint", "-alert", "k", "-at", at}, "acknowledged by is required"},
		"an ack bad time":  {[]string{"acknowledge", "-inbox", inbox, "-account", "joint", "-alert", "k", "-by", "owner", "-at", "today"}, "-at"},
		"an ack extra arg": {[]string{"acknowledge", "-inbox", inbox, "-account", "joint", "-alert", "k", "-by", "owner", "-at", at, "k2"}, "k2"},
		"extra arguments":  {append([]string{"kill-switch", "-state", "engaged"}, append(kill, "extra")...), "extra"},
	} {
		if _, err := invoke(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: run = %v, want a refusal saying %q", name, err, c.want)
		}
	}
	if entries, _ := os.ReadDir(inbox); len(entries) != 0 {
		t.Errorf("refusals left %d files in the inbox", len(entries))
	}
	args := append([]string{"kill-switch", "-state", "engaged"}, kill...)
	if _, err := invoke(t, args...); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(t, args...); err == nil || !strings.Contains(err.Error(), "already holds") {
		t.Errorf("a second record of one input in one second: %v", err)
	}
	if entries, _ := os.ReadDir(inbox); len(entries) != 1 {
		t.Errorf("the inbox holds %d files, want the one record", len(entries))
	}
}

// previousLog writes a durable log of account joint at path with
// decisions, or only a configuration when there are no decisions
// (docs/manual/restart.md).
func previousLog(t *testing.T, path string, decisions ...event.Envelope) journal.Recovery {
	t.Helper()
	return previousLogOf(t, path, "joint", decisions...)
}

// previousLogOf is previousLog for a Boost run of account.
func previousLogOf(t *testing.T, path, account string, decisions ...event.Envelope) journal.Recovery {
	t.Helper()
	return previousLogFrom(t, path, "boost/1.6.0+test", derived(validOpening(t, event.TargetWeightStrategyBoost, account)), decisions...)
}

// previousLogFrom is previousLog with the opening configuration and the
// strategy version the header and every stamp name. An opening is recorded
// as given; any other value is the payload alone, stamped at schema 7 under
// "sha256:cfg", for a log refused before its configuration is hashed.
func previousLogFrom(t *testing.T, path, strategyVersion string, configuration any, decisions ...event.Envelope) journal.Recovery {
	t.Helper()
	return previousLogThen(t, path, strategyVersion, configuration, nil, decisions...)
}

// previousLogThen is previousLogFrom with each of inputs recorded after the
// decisions, each as its own input group with no decision.
func previousLogThen(t *testing.T, path, strategyVersion string, configuration any, inputs []event.Envelope, decisions ...event.Envelope) journal.Recovery {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	open := opening{payload: configuration, schema: event.TargetWeightConfigurationSchemaVersion, hash: "sha256:cfg"}
	if o, ok := configuration.(opening); ok {
		open = o
	}
	log, err := journal.CreateLog(file, journal.NewLogHeader(open.hash, strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	stamp := func(id, eventType string, version, sequence uint64, payload any) event.Envelope {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		when := time.Date(2026, time.October, 16, 20, 0, 0, 0, time.UTC)
		return event.Envelope{ID: id, Type: eventType, SchemaVersion: uint32(version), EnvelopeVersion: event.CurrentEnvelopeVersion,
			EventTime: when, RecordedAt: when, Sequence: sequence, Source: "engine", StrategyVersion: strategyVersion,
			ConfigurationHash: open.hash, PayloadHash: event.HashPayload(raw), Payload: raw}
	}
	if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: stamp("configuration", event.TargetWeightConfigurationEventType, uint64(open.schema), 1, open.payload)}}); err != nil {
		t.Fatal(err)
	}
	if len(decisions) > 0 {
		group := []journal.Entry{{Kind: journal.KindInput, Envelope: stamp("session:1", event.SessionClosedEventType, 1, 3, map[string]string{"x": "y"})}}
		for i, d := range decisions {
			group = append(group, journal.Entry{Kind: journal.KindDecision, Envelope: stamp(d.ID, d.Type, uint64(d.SchemaVersion), uint64(i+1), d.Payload)})
		}
		if err := log.Append(group); err != nil {
			t.Fatal(err)
		}
	}
	for i, in := range inputs {
		env := stamp(in.ID, in.Type, uint64(in.SchemaVersion), uint64(4+i), nil)
		env.Payload, env.PayloadHash = in.Payload, event.HashPayload(in.Payload)
		if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: env}}); err != nil {
			t.Fatal(err)
		}
	}
	_ = file.Close()
	reread, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reread.Close() }()
	recovery, err := journal.RecoverLog(reread)
	if err != nil {
		t.Fatal(err)
	}
	return recovery
}

func encoded(t *testing.T, p any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// snapshotInput supplies a snapshot input for approval tests
// (docs/manual/restart.md).
func snapshotInput(t *testing.T, env event.Envelope, account string) event.Envelope {
	t.Helper()
	p := event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
			AccountID: account, AsOf: env.EventTime, NetLiquidation: 1000, Currency: "USD", Positions: []event.AccountPosition{},
		},
		TotalCash: 1000, SettledCash: new(1000.0),
	}
	env.ID, env.Type, env.SchemaVersion = "snapshot", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion
	env.Payload = encoded(t, p)
	env.PayloadHash = event.HashPayload(env.Payload)
	return env
}

// approvalOnlyLog records a configuration, first-run approval and any
// readings as inputs, each reconciliation with the result of its own the
// engine records (docs/manual/reconciliation.md).
func approvalOnlyLog(t *testing.T, path, strategy string, readings ...event.Envelope) {
	t.Helper()
	groups := make([][]journal.Entry, 0, len(readings))
	for _, env := range readings {
		group := []journal.Entry{{Kind: journal.KindInput, Envelope: env}}
		if env.Type == event.ReconciliationEventType {
			group = append(group, ownReconciliationResult(t, env))
		}
		groups = append(groups, group)
	}
	approvalOnlyGroups(t, path, strategy, groups...)
}

// approvalOnlyGroups records a configuration, first-run approval and groups
// as given, each an input and the decisions after it.
func approvalOnlyGroups(t *testing.T, path, strategy string, groups ...[]journal.Entry) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	version := event.ComposeStrategyVersion(strategy, targetweight.BoostRulesVersion, "test")
	open := derived(validOpening(t, strategy, "joint"))
	log, err := journal.CreateLog(file, journal.NewLogHeader(open.hash, version))
	if err != nil {
		t.Fatal(err)
	}
	when, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	approval := event.OperatorRunApprovedPayload{
		AccountID: "joint", ApprovedBy: "owner", ApprovedAt: when,
		Boost:        event.BoostStateInForce{Latched: new(false)},
		StartingBook: &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 1000, Currency: "USD"},
	}
	if strategy == event.TargetWeightStrategyMomentum {
		approval.Boost, approval.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{}
	}
	for i, input := range []struct {
		id, kind string
		version  uint32
		payload  any
	}{
		{"configuration", event.TargetWeightConfigurationEventType, open.schema, open.payload},
		{"approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, approval},
	} {
		raw := encoded(t, input.payload)
		env := event.Envelope{ID: input.id, Type: input.kind, SchemaVersion: input.version, EnvelopeVersion: event.CurrentEnvelopeVersion,
			EventTime: when, RecordedAt: when, Sequence: uint64(i + 1), Source: testSource(input.kind), StrategyVersion: version,
			ConfigurationHash: open.hash, PayloadHash: event.HashPayload(raw), Payload: raw}
		group := []journal.Entry{{Kind: journal.KindInput, Envelope: env}}
		if input.id == "approval" && strategy == event.TargetWeightStrategyMomentum {
			raw := encoded(t, event.RunApprovalAcceptedPayload{AccountID: "joint", ApprovalID: env.ID, ApprovalSequence: env.Sequence})
			accepted := env
			accepted.ID, accepted.Type, accepted.SchemaVersion, accepted.Sequence = "accepted", event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, 1
			accepted.Payload, accepted.PayloadHash, accepted.CausationID = raw, event.HashPayload(raw), env.ID
			group = append(group, journal.Entry{Kind: journal.KindDecision, Envelope: accepted})
		}
		if err := log.Append(group); err != nil {
			t.Fatal(err)
		}
	}
	for i, group := range groups {
		group = slices.Clone(group)
		for j := range group {
			group[j].Envelope.Sequence = uint64(i + 3)
			group[j].Envelope.StrategyVersion, group[j].Envelope.ConfigurationHash = version, open.hash
		}
		if err := log.Append(group); err != nil {
			t.Fatal(err)
		}
	}
}

// ownReconciliationResult is the result the engine records of reading,
// explained: a reconciliation with none of its own refuses the approval
// (ADR 0019, note of 2026-12-25).
func ownReconciliationResult(t *testing.T, reading event.Envelope) journal.Entry {
	t.Helper()
	var r event.ReconciliationPayload
	if err := json.Unmarshal(reading.Payload, &r); err != nil {
		t.Fatal(err)
	}
	raw := encoded(t, event.ReconciliationResultPayload{AccountID: r.AccountID, ReconciliationID: r.ReconciliationID, InputID: reading.ID,
		Classification: event.ReconciliationExplained, Action: event.ReconciliationActionContinue, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Explained: true, Explanations: []string{"cash-movement:x"}}},
		Detail:     "explained: x"})
	result := reading
	result.ID, result.Type, result.SchemaVersion, result.CausationID = "reconciliation-result:"+r.AccountID+":"+reading.ID, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, reading.ID
	result.Payload, result.PayloadHash = raw, event.HashPayload(raw)
	return journal.Entry{Kind: journal.KindDecision, Envelope: result}
}

func approvalReading(t *testing.T, reading string, reconciliation bool, unreadable ...string) event.Envelope {
	t.Helper()
	when, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	env := snapshotInput(t, event.Envelope{EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime: when, RecordedAt: when, Source: "test", ConfigurationHash: "sha256:cfg"}, "joint")
	env.ID = "ibkr:account.broker.snapshot:" + reading + ":" + event.AccountSnapshotEventType
	if reconciliation {
		env.ID = "ibkr:account.broker.snapshot:" + reading + ":" + event.ReconciliationEventType
		env.Type, env.SchemaVersion = event.ReconciliationEventType, event.ReconciliationSchemaVersion
		if unreadable == nil {
			unreadable = []string{}
		}
		env.Payload = encoded(t, event.ReconciliationPayload{AccountID: "joint", ReconciliationID: reading,
			AsOf: when, Trigger: event.ReconciliationTriggerMorning, Unreadable: unreadable,
			Positions: []event.AccountPosition{}, TotalCash: 0, Currency: "USD"})
		env.PayloadHash = event.HashPayload(env.Payload)
	}
	return env
}

func TestApprovalPreviousCloseCash(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		for _, tc := range []struct {
			name     string
			readings []event.Envelope
			refused  bool
		}{
			{"unpaired snapshot", []event.Envelope{approvalReading(t, "a", false)}, true},
			{"paired cash unread", []event.Envelope{approvalReading(t, "a", false), approvalReading(t, "a", true, event.ReconciliationComponentCash)}, true},
			{"paired zero cash", []event.Envelope{approvalReading(t, "a", false), approvalReading(t, "a", true)}, false},
			{"positions unread cash read", []event.Envelope{approvalReading(t, "a", true, event.ReconciliationComponentPositions), approvalReading(t, "a", false)}, false},
			{"different reading", []event.Envelope{approvalReading(t, "a", false), approvalReading(t, "b", true)}, true},
			{"latest snapshot unpaired", []event.Envelope{approvalReading(t, "a", false), approvalReading(t, "a", true), approvalReading(t, "b", false)}, true},
			{"latest snapshot paired", []event.Envelope{approvalReading(t, "a", false), approvalReading(t, "b", false), approvalReading(t, "b", true)}, false},
			{"no snapshot", nil, false},
		} {
			t.Run(strategy+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				logPath, approvalPath := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
				approvalOnlyLog(t, logPath, strategy, tc.readings...)
				_, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approvalPath, "-at", at)
				if !tc.refused {
					if err != nil {
						t.Fatal(err)
					}
					if _, err := os.ReadFile(approvalPath); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil {
					t.Error("approval succeeded with no total cash for the latest snapshot's reading")
				} else {
					for _, want := range []string{"run-1.log", "adapter would refuse", "previous close", "at its first basis selection", "IBKR", "-positions SYM=shares,...", "empty when none", "-cash <TotalCashValue>", "-currency USD", "docs/manual/reconciliation.md"} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("refusal %q does not contain %q", err, want)
						}
					}
				}
				if _, err := os.Stat(approvalPath); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("approval file exists or cannot be checked: %v", err)
				}
			})
		}
	}
}

func TestApprovalUnpairedSnapshotAcceptsStatedBook(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		for _, positions := range []string{"SPY=7", ""} {
			t.Run(strategy+"/"+positions, func(t *testing.T) {
				dir := t.TempDir()
				logPath, approvalPath := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
				approvalOnlyLog(t, logPath, strategy, approvalReading(t, "a", false))
				if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approvalPath,
					"-positions", positions, "-cash", "250.5", "-currency", "USD", "-at", at); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(approvalPath)
				if err != nil {
					t.Fatal(err)
				}
				p, err := event.DecodeOperatorRunApproved(raw)
				if err != nil {
					t.Fatal(err)
				}
				book := p.StartingBook
				if p.FirstRun() || book == nil || book.TotalCash != 250.5 || book.Currency != "USD" {
					t.Fatalf("approval does not state the fresh run's book: %+v", p)
				}
				if positions == "" && len(book.Positions) != 0 || positions != "" && (len(book.Positions) != 1 || book.Positions[0] != (event.AccountPosition{InstrumentID: "SPY", Quantity: 7})) {
					t.Errorf("stated positions %q, got %+v", positions, book.Positions)
				}
			})
		}
	}
}

// TestTheApprovalStatesWhatThePreviousLogEndsIn: the tool writes the owner's
// operator.run.approved file for a fresh run (ADR 0027, amended 2026-10-17)
// from the previous log itself: its file name and final record hash,
// Boost's latch, and the incident it ended in, carried in force with its
// state and sale attempt, or cleared by its ID when the owner says so. It
// warns that a kill switch left engaged is released by a fresh run.
func TestTheApprovalStatesWhatThePreviousLogEndsIn(t *testing.T) {
	dir := t.TempDir()
	halted := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	decided := event.Envelope{ID: "targets-decided:joint:1", Type: event.TargetsDecidedEventType, SchemaVersion: event.TargetsDecidedSchemaVersion,
		Payload: encoded(t, boostDecision(true))}
	logPath := filepath.Join(dir, "run-1.log")
	recovery := previousLog(t, logPath, decided, halted)

	carried := filepath.Join(dir, "carried.json")
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", carried, "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(carried)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	if p.StartingBook != nil || p.PreviousLog != "run-1.log" || p.PreviousLogFinalHash != recovery.FinalRecordHash || !*p.Boost.Latched || p.IncidentInForce == nil ||
		p.IncidentInForce.IncidentID != "engine-state:joint:1" || p.IncidentInForce.State != event.EngineStateHalted || *p.IncidentInForce.SaleAttempted {
		t.Errorf("approval %+v", p)
	}
	for _, want := range []string{"run-1.log", "halted", "engine-state:joint:1", carried, "-approval"} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to say %q", out, want)
		}
	}

	cleared := filepath.Join(dir, "cleared.json")
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", cleared, "-clear-incident", "engine-state:joint:1", "-at", at); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(cleared)
	if p, err = event.DecodeOperatorRunApproved(raw); err != nil || p.IncidentID != "engine-state:joint:1" || p.IncidentInForce != nil {
		t.Errorf("cleared: %+v %v", p, err)
	}

	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no log":                   {[]string{"approve", "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "a.json")}, "-log"},
		"no out":                   {[]string{"approve", "-log", logPath, "-account", "joint", "-by", "owner"}, "-out"},
		"an existing approval":     {[]string{"approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", carried, "-at", at}, "already exists"},
		"another incident cleared": {[]string{"approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "b.json"), "-clear-incident", "x", "-at", at}, "engine-state:joint:1"},
		"no approver":              {[]string{"approve", "-log", logPath, "-account", "joint", "-out", filepath.Join(dir, "c.json"), "-at", at}, "approved by"},
		"a missing log":            {[]string{"approve", "-log", filepath.Join(dir, "absent.log"), "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "d.json"), "-at", at}, "absent.log"},
	} {
		if _, err := invoke(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: run = %v, want a refusal saying %q", name, err, c.want)
		}
	}

	short := filepath.Join(dir, "run-2.log")
	previousLog(t, short)
	if _, err := invoke(t, "approve", "-log", short, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "e.json"), "-at", at); err == nil || !strings.Contains(err.Error(), "nothing past its configuration") {
		t.Errorf("a log cut short: %v", err)
	}
	damaged := filepath.Join(dir, "run-3.log")
	if err := os.WriteFile(damaged, []byte("not a log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(t, "approve", "-log", damaged, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "f.json"), "-at", at); err == nil || !strings.Contains(err.Error(), "run-3.log") {
		t.Errorf("a damaged log: %v", err)
	}
}

// TestTheApprovalWarnsOfAKillSwitchLeftEngaged: a fresh run starts with the
// kill switch released, so the tool says to record it again.
func TestTheApprovalWarnsOfAKillSwitchLeftEngaged(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "run-1.log")
	file, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	open := derived(validOpening(t, event.TargetWeightStrategyBoost, "joint"))
	log, err := journal.CreateLog(file, journal.NewLogHeader(open.hash, "boost/1.6.0+test"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: "joint", AsOf: time.Date(2026, time.October, 16, 15, 0, 0, 0, time.UTC), Engaged: true, Operator: "owner", Detail: "x"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := r.Envelope(1, "boost/1.6.0+test", open.hash)
	cfg.ID, cfg.Type, cfg.SchemaVersion, cfg.Source = "configuration", event.TargetWeightConfigurationEventType, open.schema, "engine"
	cfg.Payload = encoded(t, open.payload)
	cfg.PayloadHash = event.HashPayload(cfg.Payload)
	for _, e := range []event.Envelope{cfg, r.Envelope(2, "boost/1.6.0+test", open.hash)} {
		if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: e}}); err != nil {
			t.Fatal(err)
		}
	}
	_ = file.Close()
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "a.json"), "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "kill switch") || !strings.Contains(out, "operator kill-switch") {
		t.Errorf("printed %q, want a warning to engage the kill switch again", out)
	}
}

// TestTheInboxAndApprovalDirectoriesAreFlushed: a record or approval is
// reported only after its directory is flushed, so the name the tool says it
// recorded survives a power loss with the file (ADR 0027 §3).
func TestTheInboxAndApprovalDirectoriesAreFlushed(t *testing.T) {
	var flushed []string
	original := syncDirectory
	syncDirectory = func(dir string) error { flushed = append(flushed, dir); return original(dir) }
	t.Cleanup(func() { syncDirectory = original })

	inbox := t.TempDir()
	if _, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "x", "-at", at); err != nil {
		t.Fatal(err)
	}
	if len(flushed) != 1 || flushed[0] != inbox {
		t.Errorf("flushed %v after recording, want the inbox %s", flushed, inbox)
	}

	flushed = nil
	syncDirectory = func(string) error { return errors.New("injected flush fault") }
	out, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "released", "-by", "owner", "-detail", "x", "-at", "2026-10-17T15:00:00Z")
	if err == nil || !strings.Contains(err.Error(), "injected flush fault") || strings.Contains(out, "recorded") {
		t.Errorf("a failed flush: printed %q, err %v; want the fault and nothing reported recorded", out, err)
	}

	syncDirectory = func(dir string) error { flushed = append(flushed, dir); return original(dir) }
	dir := t.TempDir()
	logPath := killSwitchLog(t, dir, "joint")
	approval := filepath.Join(dir, "approvals", "a.json")
	if err := os.Mkdir(filepath.Dir(approval), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approval, "-at", at); err != nil {
		t.Fatal(err)
	}
	if len(flushed) != 1 || flushed[0] != filepath.Dir(approval) {
		t.Errorf("flushed %v after the approval, want %s", flushed, filepath.Dir(approval))
	}
}

// killSwitchLog writes dir/run-1.log: a configuration and the kill switch
// engaged for account, the log a run that ended with it engaged leaves.
func killSwitchLog(t *testing.T, dir, account string, more ...operator.Record) string {
	t.Helper()
	logPath := filepath.Join(dir, "run-1.log")
	file, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	open := derived(validOpening(t, event.TargetWeightStrategyBoost, "joint"))
	log, err := journal.CreateLog(file, journal.NewLogHeader(open.hash, "boost/1.12.0+test"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: account, AsOf: time.Date(2026, time.October, 16, 15, 0, 0, 0, time.UTC), Engaged: true, Operator: "owner", Detail: "x"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := r.Envelope(1, "boost/1.12.0+test", open.hash)
	cfg.ID, cfg.Type, cfg.SchemaVersion, cfg.Source = "configuration", event.TargetWeightConfigurationEventType, open.schema, "engine"
	cfg.Payload = encoded(t, open.payload)
	cfg.PayloadHash = event.HashPayload(cfg.Payload)
	inputs := []event.Envelope{cfg, r.Envelope(2, "boost/1.12.0+test", open.hash)}
	for i, m := range more {
		inputs = append(inputs, m.Envelope(uint64(3+i), "boost/1.12.0+test", open.hash))
	}
	for _, e := range inputs {
		if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: e}}); err != nil {
			t.Fatal(err)
		}
	}
	return logPath
}

// TestTheApprovalWarnsOfTheSwitchThisAccountLeftEngaged: only this
// account's kill switch counts; another account's release, which the
// engine refused, does not hide this account's engagement.
func TestTheApprovalWarnsOfTheSwitchThisAccountLeftEngaged(t *testing.T) {
	dir := t.TempDir()
	other, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: "ira", AsOf: time.Date(2026, time.October, 16, 16, 0, 0, 0, time.UTC), Engaged: false, Operator: "owner", Detail: "mistyped account"})
	if err != nil {
		t.Fatal(err)
	}
	logPath := killSwitchLog(t, dir, "joint", other)
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "a.json"), "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "operator kill-switch") {
		t.Errorf("printed %q, want a warning to engage the kill switch again", out)
	}
}

// TestEachClearedOrderIDIsTrimmed: "-orders a, b" names orders a and b, not
// " b".
func TestEachClearedOrderIDIsTrimmed(t *testing.T) {
	inbox := t.TempDir()
	if _, err := invoke(t, "rebalance-cleared", "-inbox", inbox, "-account", "ira", "-decision", "targets-decided:ira:2026-09-30T20:00:00Z",
		"-orders", " ira-buy-2 , ira-buy-1", "-by", "owner", "-detail", "cancelled at IBKR", "-at", at); err != nil {
		t.Fatal(err)
	}
	var p event.RebalanceClearedPayload
	if err := json.Unmarshal(inboxRecords(t, inbox)[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.ClientOrderIDs, ",") != "ira-buy-1,ira-buy-2" {
		t.Errorf("recorded orders %q, want each ID trimmed", p.ClientOrderIDs)
	}
}

// TestARecordTheEngineCouldNotReadIsRefused: the inbox belongs to the user
// that writes the owner's instructions (ti-operator on the server), and a
// record is readable through the inbox's group only, so run as anyone but
// the inbox's owner the tool would leave a record in the wrong hands; it
// refuses instead, naming the user to run it as.
func TestARecordTheEngineCouldNotReadIsRefused(t *testing.T) {
	originalOwner, originalUser := inboxOwner, effectiveUser
	t.Cleanup(func() { inboxOwner, effectiveUser = originalOwner, originalUser })
	inboxOwner = func(os.FileInfo) (int, bool) { return 4242, true }
	effectiveUser = func() int { return 501 }

	inbox := t.TempDir()
	_, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "x", "-at", at)
	if err == nil || !strings.Contains(err.Error(), "4242") || !strings.Contains(err.Error(), "sudo -u") {
		t.Errorf("err %v, want a refusal naming the inbox's owner", err)
	}
	if entries, _ := os.ReadDir(inbox); len(entries) != 0 {
		t.Errorf("the inbox holds %d file(s) after a refusal", len(entries))
	}

	effectiveUser = func() int { return 0 }
	if _, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "x", "-at", at); err == nil {
		t.Error("root wrote a record the engine's user could not read")
	}
	effectiveUser = func() int { return 4242 }
	if _, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "x", "-at", at); err != nil {
		t.Errorf("the inbox's owner: %v", err)
	}
}

// TestARecordIsReadableThroughTheInboxsGroup: the engine reads the inbox
// through its group and runs as a user other than the record's writer
// (ADR 0026, kill-switch amendment; docs/manual/operator.md, "Who can write
// an instruction"), so each record is mode 0440 in the inbox's group: the
// engine can read it, and nobody changes it by mistake; the engine's hash
// of a settled record is the guarantee, the mode a courtesy (ADR 0026, note
// of 2026-12-26). The record is written whole through the descriptor the
// mode was set on.
func TestARecordIsReadableThroughTheInboxsGroup(t *testing.T) {
	inbox := t.TempDir()
	if _, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "x", "-at", at); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Stat(inbox)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(inbox)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the inbox holds %v (%v), want one record", entries, err)
	}
	info, err := os.Stat(filepath.Join(inbox, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o440 {
		t.Errorf("the record is mode %o, want 0440", info.Mode().Perm())
	}
	raw, err := os.ReadFile(filepath.Join(inbox, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operator.Decode(raw); err != nil {
		t.Errorf("the record is not complete: %v", err)
	}
	if got, want := info.Sys().(*syscall.Stat_t).Gid, dir.Sys().(*syscall.Stat_t).Gid; got != want {
		t.Errorf("the record's group is %d, want the inbox's %d", got, want)
	}
}

// TestTheApprovalCarriesACashScopeInForce: a log that ended Degraded on a
// reconciliation's unexplained cash is approved with that cash scope carried
// in force (a restart never narrows a Degraded scope; ADR 0019, amended
// 2026-09-24), and the tool says which cash component stays frozen.
func TestTheApprovalCarriesACashScopeInForce(t *testing.T) {
	dir := t.TempDir()
	degraded := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "test",
			ScopeCashComponents: []string{event.ReconciliationComponentCash}})}
	logPath := filepath.Join(dir, "run-1.log")
	previousLog(t, logPath, degraded)

	path := filepath.Join(dir, "carried.json")
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", path, "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	if in := p.IncidentInForce; in == nil || in.State != event.EngineStateDegraded || len(in.ScopeCashComponents) != 1 || in.ScopeCashComponents[0] != event.ReconciliationComponentCash {
		t.Errorf("incident in force %+v, want degraded on %s", p.IncidentInForce, event.ReconciliationComponentCash)
	}
	if !strings.Contains(out, event.ReconciliationComponentCash) {
		t.Errorf("printed %q, want it to name the cash component %s", out, event.ReconciliationComponentCash)
	}
}

// TestTheApprovalPrintsTheOrderScopeInForce: a log that ended Degraded on
// an order is approved with that order carried in force (a restart never
// narrows a Degraded scope; ADR 0019, amended 2026-09-24), and the tool
// names the order and says that it freezes every instrument while it is
// named, since no record of the log places it (risklimit.Gate.frozen).
func TestTheApprovalPrintsTheOrderScopeInForce(t *testing.T) {
	dir := t.TempDir()
	degraded := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "test",
			ScopeOrderIDs: []string{"tw-1"}})}
	logPath := filepath.Join(dir, "run-1.log")
	previousLog(t, logPath, degraded)

	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "carried.json"), "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	if want := "degraded, orders tw-1 (every instrument frozen while one is named)"; !strings.Contains(out, want) {
		t.Errorf("printed %q, want it to contain %q", out, want)
	}
}

// TestTheFirstRunsApprovalStatesTheStartingBook: an account's first run is
// approved with the holdings and total cash the owner checked in IBKR, which
// the adapter compares the run's first reading after a close with (ADR 0019
// and ADR 0027, amended 2026-10-18); a fresh run's approval may state the
// book the owner confirms after a change no fill explains. What is stated
// is read strictly: a holding twice, a quantity or cash that is no number,
// or a first run with a previous log, is refused.
func TestTheFirstRunsApprovalStatesTheStartingBook(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.json")
	out, err := invoke(t, "approve", "-first-run", "-state-dir", dir, "-account", "joint", "-by", "owner", "-positions", "SPY=147,IEF=3", "-cash", "-4211.37", "-currency", "USD", "-out", first, "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	b := p.StartingBook
	if !p.FirstRun() || *p.Boost.Latched || b == nil || b.TotalCash != -4211.37 || b.Currency != "USD" ||
		len(b.Positions) != 2 || b.Positions[0] != (event.AccountPosition{InstrumentID: "IEF", Quantity: 3}) || b.Positions[1].Quantity != 147 {
		t.Fatalf("approval %+v, book %+v", p, b)
	}
	for _, want := range []string{"first run", "IEF 3", "SPY 147", "-4211.37", first} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to say %q", out, want)
		}
	}
	empty := filepath.Join(dir, "empty.json")
	if _, err := invoke(t, "approve", "-first-run", "-state-dir", dir, "-account", "joint", "-by", "owner", "-positions", "", "-cash", "4000", "-currency", "USD", "-out", empty, "-at", at); err != nil {
		t.Fatalf("a first run holding nothing: %v", err)
	}

	logPath := filepath.Join(dir, "run-1.log")
	previousLog(t, logPath, event.Envelope{ID: "targets-decided:joint:1", Type: event.TargetsDecidedEventType, SchemaVersion: event.TargetsDecidedSchemaVersion,
		Payload: encoded(t, boostDecision(false))})
	stated := filepath.Join(dir, "stated.json")
	out, err = invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-positions", "SPY=100", "-cash", "250.5", "-currency", "USD", "-out", stated, "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	// The book the owner typed is echoed back, as a first run's is, so a
	// typo is seen before the run starts rather than at the next halt.
	for _, want := range []string{"SPY 100", "250.5 USD"} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to echo %q", out, want)
		}
	}
	raw, _ = os.ReadFile(stated)
	if p, err = event.DecodeOperatorRunApproved(raw); err != nil || p.FirstRun() || p.StartingBook == nil || p.StartingBook.TotalCash != 250.5 {
		t.Errorf("a fresh run's approval stating the book: %+v %v", p, err)
	}

	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"a first run with a log":   {[]string{"-first-run", "-log", logPath, "-positions", "", "-cash", "1", "-currency", "USD"}, "-first-run"},
		"a first run with no cash": {[]string{"-first-run", "-positions", "", "-currency", "USD"}, "-cash"},
		"a first run, no holdings": {[]string{"-first-run", "-cash", "1", "-currency", "USD"}, "-positions"},
		"no currency":              {[]string{"-first-run", "-positions", "", "-cash", "1"}, "-currency"},
		"a holding twice":          {[]string{"-first-run", "-positions", "SPY=1,SPY=2", "-cash", "1", "-currency", "USD"}, "twice"},
		"a quantity not a count":   {[]string{"-first-run", "-positions", "SPY=1.5", "-cash", "1", "-currency", "USD"}, "SPY=1.5"},
		"cash not a number":        {[]string{"-first-run", "-positions", "", "-cash", "lots", "-currency", "USD"}, "lots"},
		"cash not finite":          {[]string{"-first-run", "-positions", "", "-cash", "NaN", "-currency", "USD"}, "NaN"},
		"half a book":              {[]string{"-log", logPath, "-cash", "1", "-currency", "USD"}, "-positions"},
		// A first run has no incident to clear; the flag is refused, never
		// dropped in silence.
		"a first run clearing an incident": {[]string{"-first-run", "-clear-incident", "engine-state:joint:1", "-positions", "", "-cash", "1", "-currency", "USD"}, "-clear-incident"},
		// The adapter reads IBKR's cash in the account's currency, USD
		// (adapter/ibkr snapshot.BASE_CURRENCY): a book in another is never
		// compared, so it is refused here.
		"a first run's book in another currency": {[]string{"-first-run", "-positions", "", "-cash", "134000", "-currency", "CAD"}, "USD"},
		"a fresh run's book in another currency": {[]string{"-log", logPath, "-positions", "", "-cash", "134000", "-currency", "CAD"}, "USD"},
		// A starting book's approval time is its cutoff (ADR 0019: a book
		// and the movements that explain it share one cutoff), so it is
		// never later than the owner's approving it.
		"a first run's book approved in the future": {[]string{"-first-run", "-positions", "", "-cash", "1", "-currency", "USD", "-at", "2999-01-01T00:00:00Z"}, "-at"},
		"a fresh run's book approved in the future": {[]string{"-log", logPath, "-positions", "", "-cash", "1", "-currency", "USD", "-at", "2999-01-01T00:00:00Z"}, "-at"},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		args := append([]string{"approve", "-account", "joint", "-by", "owner", "-out", path, "-at", at}, c.args...)
		if _, err := invoke(t, args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.want)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: an approval was written (%v); every input is validated before anything is written", name, err)
		}
	}
}

// TestTheApprovalStatesAHandSaleAsTheIncidentsAttempt: after the owner sells
// back to 98% by hand, a sale the log does not know about, -sale-attempted
// carries the incident in force with its one sale stated attempted, so the
// fresh run never makes it (ADR 0019, amended 2026-10-15). The engine
// accepts it, since stating an attempt is always accepted, and the tool
// says it stated it.
func TestTheApprovalStatesAHandSaleAsTheIncidentsAttempt(t *testing.T) {
	dir := t.TempDir()
	halted := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	logPath := filepath.Join(dir, "run-1.log")
	recovery := previousLog(t, logPath, halted)

	stated := filepath.Join(dir, "stated.json")
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", stated, "-sale-attempted", "-positions", "SPY=9", "-cash", "100", "-currency", "USD", "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(stated)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	in := p.IncidentInForce
	if in == nil || in.IncidentID != "engine-state:joint:1" || in.State != event.EngineStateHalted || !*in.SaleAttempted || in.SaleClientOrderID != "" ||
		p.PreviousLogFinalHash != recovery.FinalRecordHash {
		t.Errorf("approval %+v", p)
	}
	if !strings.Contains(out, "attempted true") || !strings.Contains(out, "-sale-attempted") {
		t.Errorf("printed %q, want it to say the sale was stated attempted by -sale-attempted", out)
	}

	plain := filepath.Join(dir, "plain.json")
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", plain, "-at", at); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(plain)
	if p, err = event.DecodeOperatorRunApproved(raw); err != nil || *p.IncidentInForce.SaleAttempted {
		t.Errorf("without the flag the approval states what the log records, not attempted: %+v %v", p, err)
	}
}

// TestSaleAttemptedIsRefusedWhenThereIsNoSaleToState: -sale-attempted is
// refused unless an incident is in force whose sale the log does not record
// as attempted, and nothing is written (ADR 0019, amended 2026-10-15).
func TestSaleAttemptedIsRefusedWhenThereIsNoSaleToState(t *testing.T) {
	dir := t.TempDir()
	halted := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	sale := event.Envelope{ID: "order-planned:joint-sale-1", Type: event.OrderPlannedEventType, SchemaVersion: event.OrderPlannedSafetyVersion,
		Payload: encoded(t, event.OrderPlannedPayload{AccountID: "joint", Tag: "engine-state:joint:1", ClientOrderID: "joint-sale-1", InstrumentID: "SPY",
			Side: event.OrderSideSell, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, Quantity: 1, LimitPrice: 99,
			NetLiquidation: 4000, HeldQuantity: 1, ReferencePrice: 100, PriceBand: 0.05,
			Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 1, WithinHolding: 1, NeverBelow: 1}})}
	attempted := filepath.Join(dir, "attempted", "run-1.log")
	normal := filepath.Join(dir, "normal", "run-1.log")
	unsold := filepath.Join(dir, "unsold", "run-1.log")
	for _, d := range []string{filepath.Dir(attempted), filepath.Dir(normal), filepath.Dir(unsold)} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	previousLog(t, attempted, halted, sale)
	previousLog(t, unsold, halted)
	normalLog := killSwitchLog(t, filepath.Dir(normal), "joint")

	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"the log already records the attempt": {[]string{"-log", attempted, "-positions", "SPY=9", "-cash", "100", "-currency", "USD"}, "already records"},
		"the log ended normal":                {[]string{"-log", normalLog, "-positions", "SPY=9", "-cash", "100", "-currency", "USD"}, "no incident"},
		"clearing the incident":               {[]string{"-log", attempted, "-clear-incident", "engine-state:joint:1", "-positions", "SPY=9", "-cash", "100", "-currency", "USD"}, "-clear-incident"},
		"a first run":                         {[]string{"-first-run", "-positions", "", "-cash", "1", "-currency", "USD"}, "-first-run"},
		"no starting book":                    {[]string{"-log", unsold}, "state the book after it"},
		"half a starting book":                {[]string{"-log", unsold, "-positions", "SPY=9", "-cash", "100"}, "state the book after it"},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		args := append([]string{"approve", "-account", "joint", "-by", "owner", "-out", path, "-sale-attempted", "-at", at}, c.args...)
		if _, err := invoke(t, args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.want)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: an approval was written (%v)", name, err)
		}
	}
}

// TestTheApprovalReadsTheAdaptersSettlementOfANeverSentSale: the previous
// run ended Halted with the incident's sale released and never sent, and
// the adapter's settle-ended-run command settled it in the file beside its
// pending file. Named with -never-sent, the settlement is checked against
// the log by the engine's own retirement rule and the approval states the
// sale not attempted, one sale retired, carrying the settlement; without it
// the sale stays attempted; a settlement the log does not bear out, or a
// file that cannot be read, refuses and writes nothing (ADR 0019, amended
// 2026-10-17, reading 4, as the owner's decision of 2026-10-22 reads it;
// fail closed, AGENTS.md).
func TestTheApprovalReadsTheAdaptersSettlementOfANeverSentSale(t *testing.T) {
	dir := t.TempDir()
	halted := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	sale := event.Envelope{ID: "order-planned:joint-sale-1", Type: event.OrderPlannedEventType, SchemaVersion: event.OrderPlannedSafetyVersion,
		Payload: encoded(t, event.OrderPlannedPayload{AccountID: "joint", Tag: "engine-state:joint:1", ClientOrderID: "joint-sale-1", InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, NetLiquidation: 4000, HeldQuantity: 5, ReferencePrice: 90, PriceBand: 0.05,
			Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 5, WithinHolding: 5, NeverBelow: 5}})}
	released := event.Envelope{ID: "order-released:joint-sale-1", Type: event.OrderReleasedEventType, SchemaVersion: event.OrderReleasedSchemaVersion,
		Payload: encoded(t, event.OrderReleasedPayload{AccountID: "joint", PlanID: "order-planned:joint-sale-1", Tag: "engine-state:joint:1", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell,
			Quantity: 5, LimitPrice: 90, Mode: event.TradingModePaper, Send: true,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 90, OrdersInDecision: 1}})}
	logPath := filepath.Join(dir, "run-1.log")
	previousLog(t, logPath, halted, sale, released)
	settlement := event.NeverSentSettlement{
		Log: "run-1.log", Run: "configuration@2026-10-16T20:00:00Z", InputID: "session:1", Evidence: event.NeverSentUnmarked,
		Retirement: event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell,
			Quantity: 5, LimitPrice: 90, Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended before the adapter sent it",
			RetiredBy: "owner", RetiredAt: time.Date(2026, time.October, 16, 21, 0, 0, 0, time.UTC)},
	}
	writeSettlements := func(name string, lines ...string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	settled := writeSettlements("pending.json.never-sent", string(encoded(t, settlement)))

	approval := filepath.Join(dir, "settled.json")
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approval, "-never-sent", settled, "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(approval)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	if in := p.IncidentInForce; in == nil || *in.SaleAttempted || in.SaleRetiredAttempts != 1 || len(in.SaleSettlements) != 1 {
		t.Errorf("approval %+v, want the sale not attempted and one retired, with its settlement", p.IncidentInForce)
	}
	for _, want := range []string{"attempted false", "joint-sale-1", "never sent"} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to say %q", out, want)
		}
	}

	// Beside -sale-attempted (the owner sold by hand), the settlement still
	// retires the never-sent order, but the fresh run makes no sale, and the
	// description never says it tries one.
	byHand := filepath.Join(dir, "by-hand.json")
	out, err = invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", byHand, "-never-sent", settled,
		"-sale-attempted", "-positions", "SPY=9", "-cash", "100", "-currency", "USD", "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "tries the sale again") || !strings.Contains(out, "stays attempted as -sale-attempted states") {
		t.Errorf("printed %q, want the sale to stay attempted as -sale-attempted states, never tried again", out)
	}

	plain := filepath.Join(dir, "plain.json")
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", plain, "-at", at); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(plain)
	if p, err = event.DecodeOperatorRunApproved(raw); err != nil || !*p.IncidentInForce.SaleAttempted {
		t.Errorf("without -never-sent the log's attempt stands: %+v %v", p, err)
	}

	mismatched := settlement
	mismatched.Retirement.Quantity = 6
	for name, c := range map[string]struct {
		file, want string
	}{
		"a settlement the log does not bear out": {writeSettlements("mismatched.never-sent", string(encoded(t, mismatched))), "joint-sale-1"},
		"a line that is not a settlement":        {writeSettlements("broken.never-sent", "not json"), "line 1"},
		"a missing file":                         {filepath.Join(dir, "absent.never-sent"), "absent.never-sent"},
	} {
		target := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", target, "-never-sent", c.file, "-at", at); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: run = %v, want a refusal saying %q", name, err, c.want)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Errorf("%s: the refused approval was written", name)
		}
	}
}

// TestTheAdaptersSettlementLineIsOneTheApprovalReads: the line the relay's
// settle-ended-run command writes (adapter/ibkr/tests/testdata, which the
// adapter's own test compares its output with byte for byte) is read by
// the approval tool's strict reader as a valid settlement.
func TestTheAdaptersSettlementLineIsOneTheApprovalReads(t *testing.T) {
	const path = "../../adapter/ibkr/tests/testdata/never_sent.jsonl"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	settlements, err := restart.ReadSettlements(raw, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(settlements) != 1 {
		t.Fatalf("read %d settlements, want the one line", len(settlements))
	}
	s := settlements[0]
	if err := s.Validate(); err != nil {
		t.Errorf("the adapter's settlement is invalid: %v", err)
	}
	if s.Log != "engine.log" || s.InputID != "session:1" || s.Evidence != event.NeverSentUnmarked || s.Retirement.ClientOrderID != "tw-paper-1" || s.Retirement.Quantity != 9 {
		t.Errorf("read %+v", s)
	}
}

// TestASettledSaleTheLogKeepsAttemptedIsNotCalledStatedByTheFlag: when the
// log itself keeps the incident's attempt spent, by an earlier sale that may
// have reached IBKR (restart.ReadEndState), the text beside a later sale's
// settlement says so, and never that the owner stated it with
// -sale-attempted.
func TestASettledSaleTheLogKeepsAttemptedIsNotCalledStatedByTheFlag(t *testing.T) {
	const incident = "engine-state:joint:1"
	settled := []event.NeverSentSettlement{{Evidence: event.NeverSentUnmarked, Retirement: event.OrderRetiredPayload{ClientOrderID: "joint-sale-2"}}}
	for byLog, want := range map[bool]string{
		true:  "the sale stays attempted, since the log does not show sale joint-sale-1 was never sent: the fresh run makes no sale",
		false: "the sale stays attempted as -sale-attempted states: the fresh run makes no sale",
	} {
		end := restart.EndState{IncidentID: incident, State: event.EngineStateHalted, SaleAttempted: byLog, SaleRetiredAttempts: 2, SaleSettlements: settled}
		if byLog {
			end.SaleClientOrderID = "joint-sale-1"
		}
		approval := event.OperatorRunApprovedPayload{IncidentInForce: &event.IncidentInForce{IncidentID: incident, State: event.EngineStateHalted,
			SaleAttempted: new(true), SaleRetiredAttempts: 2, SaleSettlements: settled}}
		var out strings.Builder
		if err := describe(&out, "run-1.log", "", end, approval, "a.json"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), want) {
			t.Errorf("attempted by the log %v: the text lacks %q:\n%s", byLog, want, out.String())
		}
	}
}

// momentumLog writes a paper IRA's durable log at path, recorded by the
// real momentum handler over cmd/engine's synthetic month (invented prices
// only) with no venue reporting on its orders, so the log ends with the
// month's buys working; it returns the orders released.
func momentumLog(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile("../engine/testdata/momentum-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Mode, cfg.AccountID = event.TradingModePaper, "DUIRA"
	asOf := time.Date(2025, time.January, 2, 21, 0, 0, 0, time.UTC)
	const version = "momentum/1.26.0+test"
	h, err := targetweight.New(version, cfg, targetweight.Options{DecideFrom: asOf})
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	log, err := journal.CreateLog(file, journal.NewLogHeader(h.ConfigurationHash(), version))
	if err != nil {
		t.Fatal(err)
	}
	recorder := journal.NewDurableRecorder(h, log, 1<<20)
	var sequence uint64
	apply := func(id, eventType string, schema uint32, at time.Time, payload json.RawMessage) {
		sequence++
		if _, err := recorder.Apply(context.Background(), event.Envelope{ID: id, Type: eventType, SchemaVersion: schema, EnvelopeVersion: event.CurrentEnvelopeVersion,
			EventTime: at, RecordedAt: at, Sequence: sequence, Source: testSource(eventType), StrategyVersion: version, ConfigurationHash: h.ConfigurationHash(),
			PayloadHash: event.HashPayload(payload), Payload: payload}); err != nil {
			t.Fatalf("apply %s: %v", id, err)
		}
	}
	apply("configuration:"+h.ConfigurationHash(), event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, asOf, encoded(t, cfg))
	month, err := os.ReadFile("../engine/testdata/momentum-month.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var lastSnapshot event.AccountCashSnapshotPayload
	var lastSnapshotID string
	for _, line := range bytes.Split(bytes.TrimSpace(month), []byte("\n")) {
		var in struct {
			Type          string          `json:"type"`
			SchemaVersion uint32          `json:"schema_version"`
			ID            string          `json:"id"`
			EventTime     time.Time       `json:"event_time"`
			Payload       json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(line, &in); err != nil {
			t.Fatal(err)
		}
		if in.Type == event.AccountSnapshotEventType {
			in.ID += ":" + event.AccountSnapshotEventType
			lastSnapshotID = in.ID
			if err := json.Unmarshal(in.Payload, &lastSnapshot); err != nil {
				t.Fatal(err)
			}
		}
		apply(in.ID, in.Type, in.SchemaVersion, in.EventTime, bytes.ReplaceAll(in.Payload, []byte(`"account_id":"trad-ira"`), []byte(`"account_id":"DUIRA"`)))
	}
	reading := event.ReconciliationPayload{AccountID: "DUIRA", ReconciliationID: lastSnapshotID,
		AsOf: lastSnapshot.AsOf, Trigger: event.ReconciliationTriggerMorning, Unreadable: []string{},
		Positions: lastSnapshot.Positions, TotalCash: lastSnapshot.TotalCash, Currency: "USD"}
	rawReading := encoded(t, reading)
	env := event.Envelope{ID: strings.TrimSuffix(lastSnapshotID, event.AccountSnapshotEventType) + event.ReconciliationEventType,
		Type: event.ReconciliationEventType, SchemaVersion: event.ReconciliationSchemaVersion, EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime: lastSnapshot.AsOf, RecordedAt: lastSnapshot.AsOf, Sequence: sequence + 1, Source: "test", StrategyVersion: version,
		ConfigurationHash: h.ConfigurationHash(), PayloadHash: event.HashPayload(rawReading), Payload: rawReading}
	if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: env}, ownReconciliationResult(t, env)}); err != nil {
		t.Fatal(err)
	}
	var orders []string
	for _, e := range recorder.Entries() {
		if e.Kind == journal.KindDecision && e.Envelope.Type == event.OrderReleasedEventType {
			var p event.OrderReleasedPayload
			if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			orders = append(orders, p.ClientOrderID)
		}
	}
	if len(orders) == 0 {
		t.Fatal("setup: the month released no order")
	}
	sort.Strings(orders)
	return orders
}

// TestAnIRAApprovalStatesTheRebalanceInProgress: from a momentum run's log
// the tool writes an IRA approval: no latch, the rebalance the log ends
// with in progress (ADR 0026, point 5), and says that the fresh run sends
// nothing for it until the owner clears it, naming the clearance to record.
func TestAnIRAApprovalStatesTheRebalanceInProgress(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "run-1.log")
	orders := momentumLog(t, logPath)
	path := filepath.Join(dir, "approval.json")
	out, err := invoke(t, "approve", "-log", logPath, "-account", "DUIRA", "-by", "owner", "-out", path, "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	const decision = "targets-decided:DUIRA:2025-01-31T21:00:00Z"
	r := p.Momentum
	if p.Boost.Latched != nil || r == nil || r.RebalanceInProgress == nil || r.RebalanceInProgress.Phase != event.RebalancePhaseBuysWorking ||
		r.RebalanceInProgress.DecisionID != decision || strings.Join(r.RebalanceInProgress.ClientOrderIDs, ",") != strings.Join(orders, ",") {
		t.Fatalf("approval %s", raw)
	}
	for _, want := range []string{"mid-rebalance", decision, orders[0], "operator rebalance-cleared", "-orders " + strings.Join(orders, ",")} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to say %q", out, want)
		}
	}
	if strings.Contains(out, "latched") {
		t.Errorf("printed %q: an IRA has no latch", out)
	}
	// The whole message, so that no instruction can be added, dropped or
	// moved: the steps and their order are the runbook's "A restart
	// mid-rebalance", for an engine already stopped, and every order has ended
	// at IBKR before the adapter starts on the fresh run, which would
	// otherwise refuse IBKR's report on it and stop the adapter.
	clearance := "operator rebalance-cleared -decision " + decision + " -orders " + strings.Join(orders, ",")
	expected := "run-1.log ends mid-rebalance: " + decision + ", decided at 2025-01-31T21:00:00Z, buys-working, orders " + strings.Join(orders, ", ") +
		" not terminal; the fresh run sends nothing for it, and decides no later month, until it is cleared; it ended normal\n" +
		"The fresh run refuses IBKR's report on these orders and the adapter stops, so every order must have ended at IBKR before the adapter starts on the fresh run. " +
		"The steps below are for an engine that is already stopped. If the engine is still running, do not follow them: see \"If the engine is running the rebalance it released itself\" " +
		"or \"If the engine is running a fresh run whose approval carried the rebalance in\" in docs/runbooks/missed-rebalance.md, \"A restart mid-rebalance\". " +
		"If the engine is already stopped, in this order: " +
		"(1) keep the adapter and the engine stopped, stopping the adapter first; " +
		"(2) end every order of the program's at IBKR, until none is open or cancel-pending, then wait for the end of the session; " +
		"(3) check each IBKR execution against `journal-query fills` on the run that released the orders: match the order reference to `client_order_id` and the execution ID to `fill_id`, " +
		"compare shares for each match, count each execution once and only if `engine` says `accepted`, and check again that IBKR shows no open order; " +
		"if either ID is uncertain, a row says `refused` or `not recorded`, or either side has an unmatched trade, do not clear or restart: keep the adapter stopped and ask the developer; " +
		"(4) write the approval, as this command does; every book it states must have been read in IBKR after step 2; " +
		"if this approval was written before steps 1 to 3 were done, or its stated book was read before step 2 finished, do them, then write a new approval to a new output file, before step 5; " +
		"(5) start the fresh run's engine with the approval, leaving the adapter stopped (docs/runbooks/durable-log.md, \"Start a fresh run after an earlier one\"); " +
		"(6) record `" + clearance + "`, with the inbox and account as in \"A stuck rebalance\"; " +
		"(7) start the adapter\n" +
		"wrote " + path + "; step 5 uses the approval written after steps 1 to 3, with any stated book read in IBKR after step 2\n"
	if out != expected {
		t.Errorf("printed %q, want %q", out, expected)
	}
	if strings.Count(out, "start the adapter") != 1 || !strings.Contains(out, "(7) start the adapter\n") {
		t.Errorf("printed %q: only the last step starts the adapter", out)
	}
}

// TestAnIRAFirstRunsApprovalStatesNoRebalance: -strategy momentum writes an
// IRA's first-run approval: the starting book and no rebalance in progress.
func TestAnIRAFirstRunsApprovalStatesNoRebalance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "first.json")
	if _, err := invoke(t, "approve", "-first-run", "-strategy", "momentum", "-account", "DUIRA", "-by", "owner", "-positions", "", "-cash", "10000", "-currency", "USD", "-out", path, "-at", at); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil || !p.FirstRun() || p.Momentum == nil || p.Momentum.RebalanceInProgress != nil || p.Boost.Latched != nil {
		t.Fatalf("approval %s, %v", raw, err)
	}
	if _, err := invoke(t, "approve", "-first-run", "-strategy", "turtle", "-account", "DUIRA", "-by", "owner", "-positions", "", "-cash", "1", "-currency", "USD", "-out", path+"2", "-at", at); err == nil || !strings.Contains(err.Error(), "-strategy") {
		t.Errorf("an unknown -strategy: %v", err)
	}
}

// TestTheApprovalPlacesTheOrdersInForce: the approval states the instrument
// of an order its incident names, from the log's own order records, and the
// tool says the order freezes that instrument ("an affected order freezes
// its instrument", ADR 0019, amended 2026-09-24).
func TestTheApprovalPlacesTheOrdersInForce(t *testing.T) {
	dir := t.TempDir()
	released := event.Envelope{ID: "order-released:tw-1", Type: event.OrderReleasedEventType, SchemaVersion: event.OrderReleasedSchemaVersion,
		Payload: encoded(t, event.OrderReleasedPayload{AccountID: "joint", PlanID: "p", Tag: "d", ClientOrderID: "tw-1", InstrumentID: "SPY", Side: event.OrderSideSell,
			Quantity: 1, LimitPrice: 1, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 100, ReferencePrice: 1, OrdersInDecision: 1}})}
	degraded := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "test",
			ScopeOrderIDs: []string{"tw-1"}})}
	logPath, path := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "carried.json")
	previousLog(t, logPath, released, degraded)

	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", path, "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		t.Fatalf("the engine would refuse the approval: %v", err)
	}
	if named := p.IncidentInForce.ScopeOrderInstruments; len(named) != 1 || named[0] != (event.OrderInstrument{OrderID: "tw-1", InstrumentID: "SPY"}) {
		t.Errorf("scope order instruments %v, want tw-1 on SPY", named)
	}
	if want := "degraded, orders tw-1 (SPY) (each freezing its instrument)"; !strings.Contains(out, want) {
		t.Errorf("printed %q, want it to contain %q", out, want)
	}
}

// boostDecision is a synthetic Boost decision as an engine records one, its
// latch after it latched.
func boostDecision(latched bool) event.TargetsDecidedPayload {
	closed := time.Date(2026, time.October, 16, 20, 0, 0, 0, time.UTC)
	return event.TargetsDecidedPayload{
		AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: closed, SessionPeriodEnd: closed,
		Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 1}},
		Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100, LatchedAfter: latched},
	}
}

// testSource is the source an envelope of eventType carries: the engine's
// for the configuration and the approval, the inputs the engine records
// itself (ADR 0027, amended 2026-10-17), and the adapter's otherwise.
func testSource(eventType string) string {
	if eventType == event.TargetWeightConfigurationEventType || eventType == event.OperatorRunApprovedEventType {
		return "engine"
	}
	return "test"
}

// TestAnotherAccountsLogIsNeverApproved: a previous log whose opening
// configuration names another account is refused, and no approval is
// written, so nothing it records reaches this account's next run
// (docs/manual/restart.md, "A previous run of another account").
func TestAnotherAccountsLogIsNeverApproved(t *testing.T) {
	dir := t.TempDir()
	halted := event.Envelope{ID: "engine-state:other:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	logPath := filepath.Join(dir, "run-1.log")
	previousLogOf(t, logPath, "other", halted)
	out := filepath.Join(dir, "a.json")
	_, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	if err == nil || !strings.Contains(err.Error(), "run-1.log") || !strings.Contains(err.Error(), `names account "other"`) {
		t.Errorf("approve = %v, want a refusal naming run-1.log and its account", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("an approval was written for another account's log: %v", err)
	}
}

// TestAForeignLogIsRefusedForItsIdentityFirst: another account's log is
// refused for its identity before anything it records is read, so its own
// end state, or the settlements file given for it, never answers in place
// of the identity refusal (docs/manual/restart.md, "A previous run of
// another account"; fail closed, AGENTS.md).
func TestAForeignLogIsRefusedForItsIdentityFirst(t *testing.T) {
	undecodable := event.Envelope{ID: "targets:other:1", Type: event.TargetsDecidedEventType, SchemaVersion: event.TargetsDecidedSchemaVersion,
		Payload: json.RawMessage(`{"account_id":"other","strategy_id":"boost"}`)}
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{name: "an end state its own reading refuses"},
		{name: "a settlements file that cannot be read", extra: []string{"-never-sent", "missing-settlements.jsonl"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "a.json")
			previousLogOf(t, logPath, "other", undecodable)
			args := append([]string{"approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", out, "-at", at}, tc.extra...)
			for i, a := range args {
				if a == "missing-settlements.jsonl" {
					args[i] = filepath.Join(dir, a)
				}
			}
			_, err := invoke(t, args...)
			if err == nil || !strings.Contains(err.Error(), "run-1.log is refused as the previous run") || !strings.Contains(err.Error(), `names account "other"`) {
				t.Errorf("approve = %v, want the identity refusal of run-1.log", err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("an approval was written for another account's log: %v", err)
			}
		})
	}
}

// TestAnUnreadableIdentityIsNeverApproved: a recovered log with committed
// records past its configuration is approved only when its identity reads
// without doubt; a configuration missing its account, with an empty
// strategy, or stamped with another strategy's version is refused, naming
// the log, and no approval is written (docs/manual/restart.md, "A previous
// run of another account"; ADR 0017's identity rule).
func TestAnUnreadableIdentityIsNeverApproved(t *testing.T) {
	decided := event.Envelope{ID: "targets:joint:1", Type: event.TargetsDecidedEventType, SchemaVersion: event.TargetsDecidedSchemaVersion,
		Payload: encoded(t, boostDecision(false))}
	for _, tc := range []struct {
		name            string
		strategyVersion string
		configuration   any
		refusal         string
	}{
		{name: "its own run", strategyVersion: "boost/1.6.0+test", configuration: derived(validOpening(t, event.TargetWeightStrategyBoost, "joint"))},
		{name: "no account_id", strategyVersion: "boost/1.6.0+test", configuration: map[string]string{"strategy_id": "boost"}, refusal: `"account_id"`},
		{name: "an empty strategy_id", strategyVersion: "boost/1.6.0+test", configuration: map[string]string{"strategy_id": "", "account_id": "joint"}, refusal: `"strategy_id"`},
		{name: "a stamp naming another strategy", strategyVersion: "momentum/1.6.0+test", configuration: derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), refusal: "momentum"},
		{name: "another account's configuration hash", strategyVersion: "boost/1.6.0+test", configuration: underHash(validOpening(t, event.TargetWeightStrategyBoost, "joint"), derived(validOpening(t, event.TargetWeightStrategyBoost, "other")).hash), refusal: "not the configuration hash"},
		{name: "a hash over another mode", strategyVersion: "boost/1.6.0+test", configuration: underHash(validOpening(t, event.TargetWeightStrategyBoost, "joint"), derived(withMode(validOpening(t, event.TargetWeightStrategyBoost, "joint"), event.TradingModeDryRun)).hash), refusal: "not the configuration hash"},
		{name: "schema 6", strategyVersion: "boost/1.6.0+test", configuration: atSchema(derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), 6), refusal: "schema version 6"},
		{name: "a placeholder hash", strategyVersion: "boost/1.6.0+test", configuration: underHash(validOpening(t, event.TargetWeightStrategyBoost, "joint"), "sha256:cfg"), refusal: "not the configuration hash"},
		{name: "identity only", strategyVersion: "boost/1.6.0+test", configuration: opening{payload: map[string]string{"strategy_id": "boost", "account_id": "joint"}, schema: 7, hash: derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")).hash}, refusal: "not the configuration hash"},
		{name: "an unknown field", strategyVersion: "boost/1.6.0+test", configuration: withExtra(t, derived(validOpening(t, event.TargetWeightStrategyBoost, "joint"))), refusal: "does not decode strictly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath, out := filepath.Join(dir, "run-7.log"), filepath.Join(dir, "a.json")
			if recovery := previousLogFrom(t, logPath, tc.strategyVersion, tc.configuration, decided); len(recovery.Entries) < 2 {
				t.Fatalf("the log holds %d committed entries, want at least two", len(recovery.Entries))
			}
			_, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("its own run's log is refused: %v", err)
				}
				if _, err := os.Stat(out); err != nil {
					t.Errorf("no approval was written for its own run: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "run-7.log is refused as the previous run") || !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("approve = %v, want a refusal of run-7.log naming %s", err, tc.refusal)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("an approval was written for a log whose identity does not read: %v", err)
			}
		})
	}
}

// TestApproveAmbiguousListing: the previous run ended Halted with the
// incident's sale released, and a later broker listing names the sale's
// client order ID with no instrument. That listing could name the sale, so
// no approval is written from the log, with or without the adapter's
// settlement, the owner's hand sale, a stated book or a clearance, and the
// refusal names the listing and the log. A clear listing instead lets the
// settlement through (ADR 0019, amended 2026-10-17, reading 4;
// docs/manual/restart.md; fail closed, AGENTS.md).
func TestApproveAmbiguousListing(t *testing.T) {
	halted := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	sale := event.Envelope{ID: "order-planned:joint-sale-1", Type: event.OrderPlannedEventType, SchemaVersion: event.OrderPlannedSafetyVersion,
		Payload: encoded(t, event.OrderPlannedPayload{AccountID: "joint", Tag: "engine-state:joint:1", ClientOrderID: "joint-sale-1", InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, NetLiquidation: 4000, HeldQuantity: 5, ReferencePrice: 90, PriceBand: 0.05,
			Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 5, WithinHolding: 5, NeverBelow: 5}})}
	released := event.Envelope{ID: "order-released:joint-sale-1", Type: event.OrderReleasedEventType, SchemaVersion: event.OrderReleasedSchemaVersion,
		Payload: encoded(t, event.OrderReleasedPayload{AccountID: "joint", PlanID: "order-planned:joint-sale-1", Tag: "engine-state:joint:1", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell,
			Quantity: 5, LimitPrice: 90, Mode: event.TradingModePaper, Send: true,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 90, OrdersInDecision: 1}})}
	listing := func(id, raw string) event.Envelope {
		return event.Envelope{ID: id, Type: event.BrokerSnapshotEventType, SchemaVersion: event.BrokerSnapshotSchemaVersion, Payload: json.RawMessage(raw)}
	}
	partial := listing("broker:partial", `{"account_id":"joint","open_orders":[{"broker_order_id":"7","client_order_id":"joint-sale-1"}]}`)
	cleared := listing("broker:clear", `{"account_id":"joint","open_orders":[]}`)
	settlement := event.NeverSentSettlement{
		Log: "run-1.log", Run: "configuration@2026-10-16T20:00:00Z", InputID: "session:1", Evidence: event.NeverSentUnmarked,
		Retirement: event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell,
			Quantity: 5, LimitPrice: 90, Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended before the adapter sent it",
			RetiredBy: "owner", RetiredAt: time.Date(2026, time.October, 16, 21, 0, 0, 0, time.UTC)},
	}
	for name, inputs := range map[string][]event.Envelope{"a partial listing": {partial}, "a partial listing, then a clear one": {partial, cleared}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "run-1.log")
			previousLogThen(t, logPath, "boost/1.6.0+test", derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), inputs, halted, sale, released)
			settled := filepath.Join(dir, "pending.json.never-sent")
			if err := os.WriteFile(settled, append(encoded(t, settlement), '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			for how, extra := range map[string][]string{
				"plain":            nil,
				"with -never-sent": {"-never-sent", settled},
				"with a hand sale": {"-sale-attempted", "-positions", "SPY=9", "-cash", "100", "-currency", "USD"},
				"with a book":      {"-positions", "SPY=9", "-cash", "100", "-currency", "USD"},
				"with a clearance": {"-clear-incident", "engine-state:joint:1"},
			} {
				out := filepath.Join(dir, strings.ReplaceAll(how, " ", "-")+".json")
				args := append([]string{"approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", out, "-at", at}, extra...)
				_, err := invoke(t, args...)
				if err == nil || !strings.Contains(err.Error(), "broker:partial") || !strings.Contains(err.Error(), "run-1.log") {
					t.Errorf("%s: run = %v, want a refusal naming broker:partial in run-1.log", how, err)
				}
				if _, err := os.Stat(out); !os.IsNotExist(err) {
					t.Errorf("%s: the refused approval was written", how)
				}
			}
		})
	}
	t.Run("a clear listing", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "run-1.log")
		previousLogThen(t, logPath, "boost/1.6.0+test", derived(validOpening(t, event.TargetWeightStrategyBoost, "joint")), []event.Envelope{cleared}, halted, sale, released)
		settled := filepath.Join(dir, "pending.json.never-sent")
		if err := os.WriteFile(settled, append(encoded(t, settlement), '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "settled.json")
		if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", out, "-never-sent", settled, "-at", at); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if p, err := event.DecodeOperatorRunApproved(raw); err != nil || *p.IncidentInForce.SaleAttempted || len(p.IncidentInForce.SaleSettlements) != 1 {
			t.Errorf("approval %+v, %v, want the settled sale not attempted", p, err)
		}
	})
}
