package main

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// A paper IRA's account.broker.snapshot that repeats a key below its top
// level is refused before it is read: the engine commits it with one
// version 1 mark, applies no later input, and stops; the next start, a
// resume or a fresh run, refuses the log for a person and keeps it in
// place (ADR 0027, "How it is read"; docs/manual/restart.md, "The stop
// sentence").
func TestAnAmbiguousBrokerSnapshotStopsTheRunAndBothStarts(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	at := time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC)
	ambiguous := json.RawMessage(`{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:01:00Z","market_open":true,"unreadable":[],` +
		`"net_liquidation":10000,"excess_liquidity":10000,"positions":[{"instrument_id":"SPY","quantity":1,"quantity":2}],"open_orders":[]}`)
	err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:ambiguous", at.Add(time.Minute), ambiguous)
	if want := `account.broker.snapshot payload: key "quantity" is stated more than once, at positions[0].quantity`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the snapshot = %v, want %s", err, want)
	}
	later := event.BrokerSnapshotPayload{AccountID: cfg.AccountID, AsOf: at.Add(2 * time.Minute), MarketOpen: true, Unreadable: []string{},
		NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(2*time.Minute), later); err == nil {
		t.Error("an input after the refused snapshot was applied")
	}
	_ = feed.client.Close()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("run = %v, want the refusal to stop it", err)
	}

	// The committed input repeats its key, so the reader refuses the log
	// whole, before any mark is read: stop for a person, keep it in place.
	_, err = recoverLogFile(opts.logPath)
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) || repeated.Key != "quantity" {
		t.Fatalf("the log reads back as %v, want the repeated key refused", err)
	}
	for name, start := range map[string]options{"resume": momentumOptions(t, dir), "fresh run": momentumOptions(t, dir)} {
		start.mode, start.configPath = modePaper, opts.configPath
		start.outPath, start.logPath = filepath.Join(dir, "next.journal"), filepath.Join(dir, "next.log")
		if name == "resume" {
			start.resumePath = opts.logPath
		} else {
			start.asOf = "2025-02-03T21:00:00Z"
			start.approvalPath = writeJSON(t, "fresh-approval.json", event.OperatorRunApprovedPayload{
				AccountID: cfg.AccountID, PreviousLog: filepath.Base(opts.logPath), PreviousLogFinalHash: strings.Repeat("0", 64),
				ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC), Momentum: &event.MomentumStateInForce{},
			})
		}
		refuse(t, name, start, "stop for a person, keep the log unchanged")
	}
}
