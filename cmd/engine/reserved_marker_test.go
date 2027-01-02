package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// refusalGroups builds constructed log groups: group marks any input as
// refused with a valid version 1 mark, and fill does so for an execution
// fill input with the given ID.
func refusalGroups(t *testing.T, comp composition) (group func(event.Envelope, string, uint64) []journal.Entry, fill func(string, string, uint64) []journal.Entry) {
	t.Helper()
	group = func(in event.Envelope, reason string, seq uint64) []journal.Entry {
		in.Sequence, in.Source = seq, feedSource(t, in.Type)
		mark := conclusionEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, event.InputRefusedSchemaVersion,
			event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
		return []journal.Entry{{Kind: journal.KindInput, Envelope: in}, {Kind: journal.KindDecision, Envelope: replay.Stamp(in, mark, seq-1)}}
	}
	fill = func(id, reason string, seq uint64) []journal.Entry {
		return group(fillInput(t, comp, id, fmt.Sprintf("execution:%d", seq)), reason, seq)
	}
	return group, fill
}

// fillInput is an execution fill input on the composed account.
func fillInput(t *testing.T, comp composition, id, fillID string) event.Envelope {
	t.Helper()
	p := event.TargetWeightFillPayload{AccountID: comp.accountID, ClientOrderID: "tw-unknown", FillID: fillID,
		InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 1, Price: 100, FilledAt: boostSession(0)}
	return conclusionEnvelope(t, comp.configEnvelope, id, event.FillEventType, p.SchemaVersion(), p)
}

// Construct crash logs directly because the live recorder rejects these
// refusals before append. The durable mark must stop resume before log
// creation (ADR 0030 §4, docs/manual/restart.md, "The stop sentence").
func TestResumeRefusesAConstructedReservedMarkerRefusal(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	startCheck(t, err)
	const marker = "(PANIC=synthetic"
	group, fill := refusalGroups(t, comp)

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
		{"ID with a line break", fill("fill:"+marker+"\nforged", "synthetic refusal", 2), nil, "", nil},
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
				// The recorded type and ID are untrusted, so the error
				// prints them Go-quoted: a line break cannot forge a line.
				want := `engine: -resume refuses this log: input "execution.fill" ` + strconv.Quote(tc.first[0].Envelope.ID) + ` was refused with the reserved panic diagnostic in its ID or reason, so the log cannot be resumed (docs/manual/restart.md, "The stop sentence")`
				if err == nil || err.Error() != want {
					t.Errorf("run() = %v, want %s", err, want)
				}
				if err != nil && strings.ContainsAny(err.Error(), "\n\r") {
					t.Errorf("run() error holds a raw line break: %q", err.Error())
				}
			}
		})
	}
}

// The restart pre-check inspects only valid refusal marks. An accepted
// input carrying the marker in its ID or payload, beside an ordinary
// refusal, still resumes (ADR 0030 §4, docs/manual/restart.md, "The stop
// sentence").
func TestResumeAcceptsReservedMarkerInAcceptedInputs(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	startCheck(t, err)
	const marker = "(PANIC=synthetic"
	_, fill := refusalGroups(t, comp)
	accepted := func(id, fillID string, seq uint64) journal.Entry {
		in := fillInput(t, comp, id, fillID)
		in.Sequence, in.Source = seq, feedSource(t, in.Type)
		return journal.Entry{Kind: journal.KindInput, Envelope: in}
	}
	log := journal.Recovery{Header: logHeader(comp), Entries: []journal.Entry{
		{Kind: journal.KindInput, Envelope: comp.configEnvelope},
		accepted("fill:"+marker, "execution:2", 2),
		accepted("fill:payload", "execution:"+marker, 3),
	}}
	log.Entries = append(log.Entries, fill("fill:ordinary", "ordinary refusal", 4)...)
	if refusals := journal.Refusals(log.Entries); len(refusals) != 1 {
		t.Fatalf("got %d refusal marks, want the one ordinary refusal", len(refusals))
	}
	if err := resumeRefusal(log.Entries); err != nil {
		t.Errorf("resumeRefusal() = %v, want nil", err)
	}
	if err := checkResumable(log, log.Header, comp.configEnvelope); err != nil {
		t.Errorf("checkResumable() = %v, want nil", err)
	}
}

// A counted fill's live version 2 mark stops resume as a processing
// failure before the reserved diagnostic check or log creation (ADR 0030 §§3–4).
func TestResumeRefusesALiveKeptReservedMarkerGroup(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	startCheck(t, err)
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.resumePath = filepath.Join(dir, "crash.log")
	file, err := os.Create(opts.resumePath)
	startCheck(t, err)
	log, err := journal.CreateLog(file, logHeader(comp))
	startCheck(t, err)
	in := fillInput(t, comp, "fill:(PANIC=synthetic", "execution:2")
	in.Sequence, in.Source = 2, feedSource(t, in.Type)
	var applied int
	h := failsAfterCounting(t, &applied, func(e event.Envelope) bool { return e.ID == in.ID })
	r := journal.NewDurableRecorder(h, log, journal.DefaultMaxRecords)
	_, err = r.Apply(t.Context(), comp.configEnvelope)
	startCheck(t, err)
	out, stop := r.Apply(t.Context(), in)
	startCheck(t, file.Close())
	if _, ok := r.Committed(in.ID); !ok || stop == nil || !r.Failed() || len(out) != 0 {
		t.Fatalf("committed=%t failed=%t released=%d error=%v", ok, r.Failed(), len(out), stop)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err = run(ctx, opts, io.Discard)
	if !errors.Is(err, journal.ErrProcessingFailed) || !strings.Contains(err.Error(), "-resume") || !strings.Contains(err.Error(), processingFailedReason) {
		t.Errorf("got %v, want resume refused for the counted fill's processing failure", err)
	}
	if _, err := os.Stat(opts.logPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected no new log, stat returned %v", err)
	}
}
