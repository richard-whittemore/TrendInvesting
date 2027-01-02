package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// Construct crash logs directly because the live recorder rejects these
// refusals before append. The durable mark must stop resume before log
// creation (ADR 0030 §4, docs/manual/restart.md, "The stop sentence").
func TestResumeRefusesAConstructedReservedMarkerRefusal(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	startCheck(t, err)
	const marker = "(PANIC=synthetic"
	group := func(in event.Envelope, reason string, seq uint64) []journal.Entry {
		in.Sequence, in.Source = seq, feedSource(t, in.Type)
		mark := conclusionEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, event.InputRefusedSchemaVersion,
			event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
		return []journal.Entry{{Kind: journal.KindInput, Envelope: in}, {Kind: journal.KindDecision, Envelope: replay.Stamp(in, mark, seq-1)}}
	}
	fill := func(id, reason string, seq uint64) []journal.Entry {
		p := event.TargetWeightFillPayload{AccountID: comp.accountID, ClientOrderID: "tw-unknown", FillID: fmt.Sprintf("execution:%d", seq),
			InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 1, Price: 100, FilledAt: boostSession(0)}
		return group(conclusionEnvelope(t, comp.configEnvelope, id, event.FillEventType, p.SchemaVersion(), p), reason, seq)
	}

	// Each existing stop comes after a valid marked refusal so a check
	// that returns too early would hide it (ADR 0030 §§3–4).
	first := fill("z", "refused "+marker, 2)
	invalid := fill("bad", "refused", 3)
	invalid[1].Envelope.CausationID = "wrong"
	snapshot := event.BrokerSnapshotPayload{AccountID: comp.accountID, AsOf: boostSession(0), Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	observation := group(conclusionEnvelope(t, comp.configEnvelope, "snapshot", event.BrokerSnapshotEventType, snapshot.SchemaVersion(), snapshot), "refused observation", 3)
	failed := fill("failed", "refused", 3)
	in := failed[0].Envelope
	failed[1].Envelope = replay.Stamp(in, conclusionEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, event.InputProcessingFailedVersion,
		event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: processingFailedReason}), 2)
	twice := fill("twice", "refused", 3)
	twice = append(twice, twice[1])
	twice[2].Envelope.Sequence++

	for _, tc := range []struct {
		name         string
		first, later []journal.Entry
		precedence   string
		sentinel     error
	}{
		{"ID only", fill("fill:"+marker, "synthetic refusal", 2), nil, "", nil},
		{"reason only", fill("fill:first", "refused "+marker, 2), nil, "", nil},
		{"first in log", first, fill("a", "later "+marker, 3), "", nil},
		{"invalid mark", first, invalid, "inspect invalid mark input-refused:bad", nil},
		{"observation", first, observation, "the run stopped for a person at account.broker.snapshot snapshot", nil},
		{"processing failure", first, failed, "", journal.ErrProcessingFailed},
		{"duplicate mark", first, twice, "", journal.ErrMoreThanOneMark},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := journal.Recovery{Header: logHeader(comp), Entries: []journal.Entry{{Kind: journal.KindInput, Envelope: comp.configEnvelope}}}
			log.Entries = append(log.Entries, tc.first...)
			log.Entries = append(log.Entries, tc.later...)
			path := rewriteLog(t, "crash.log", log, log.Header, nil, nil)
			opts := boostOptions(t, filepath.Dir(path))
			opts.resumePath = path
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := run(ctx, opts, io.Discard)
			if _, statErr := os.Stat(opts.logPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("expected no new log, stat returned %v", statErr)
			}
			switch {
			case tc.sentinel != nil:
				if !errors.Is(err, tc.sentinel) {
					t.Errorf("got %v, want %v", err, tc.sentinel)
				}
			case tc.precedence != "":
				if err == nil || !strings.Contains(err.Error(), tc.precedence) {
					t.Errorf("got %v, want %q", err, tc.precedence)
				}
			default:
				startCheck(t, refusalStop(log.Entries))
				want := fmt.Sprintf(`engine: -resume refuses this log: input execution.fill %s was refused with the reserved panic diagnostic in its ID or reason, so the log cannot be resumed (docs/manual/restart.md, "The stop sentence")`, tc.first[0].Envelope.ID)
				if err == nil || err.Error() != want {
					t.Errorf("run() = %v, want %s", err, want)
				}
			}
		})
	}
}
