package journal_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// nestedInput is an input whose payload nests depth levels, repeat-free.
func nestedInput(depth int) journal.Entry {
	envelope := testEnvelope(1)
	envelope.Payload = json.RawMessage(`{"x":` + strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1) + `}`)
	envelope.PayloadHash = event.HashPayload(envelope.Payload)
	return journal.Entry{Kind: journal.KindInput, Envelope: envelope}
}

// TestTheLivePayloadBoundIsTheDeepestALogReadsBack pins the relation the
// live engine's bound rests on: a payload at event.LivePayloadKeyDepth,
// written through LogWriter.Append, reads back clean. One or two levels
// deeper is never made durable: the line's encoder refuses it at its own
// depth bound, so Append fails, writes no byte, and the log reads back clean
// with no entry (ADR 0027, "How it is read"; fail closed, AGENTS.md).
func TestTheLivePayloadBoundIsTheDeepestALogReadsBack(t *testing.T) {
	t.Parallel()
	if event.LivePayloadKeyDepth != 9997 {
		t.Fatalf("LivePayloadKeyDepth = %d, want 9997", event.LivePayloadKeyDepth)
	}
	d := &disk{}
	log := createLog(t, d)
	entry := nestedInput(event.LivePayloadKeyDepth)
	appendGroups(t, log, []journal.Entry{entry})
	assertEntries(t, recoverLog(t, d.durable).Entries, []journal.Entry{entry})

	for _, depth := range []int{event.LivePayloadKeyDepth + 1, event.LivePayloadKeyDepth + 2} {
		d := &disk{}
		log := createLog(t, d)
		header := bytes.Clone(d.durable)
		if err := log.Append([]journal.Entry{nestedInput(depth)}); err == nil {
			t.Fatalf("depth %d: Append() took the group, want it refused", depth)
		}
		if !bytes.Equal(d.durable, header) || !bytes.Equal(d.written.Bytes(), header) {
			t.Errorf("depth %d: the refused Append left the log's bytes changed, want them byte-identical to its header", depth)
		}
		recovery, err := journal.RecoverLog(bytes.NewReader(d.durable))
		if err != nil || len(recovery.Entries) != 0 {
			t.Errorf("depth %d: after the refused Append: entries %d, error %v; want a clean log with no entry", depth, len(recovery.Entries), err)
		}
	}
}
