package journal_test

import (
	"bytes"
	"encoding/json"
	"errors"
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
// written through LogWriter.Append, reads back clean. One a level deeper
// is never made durable: the line's encoder refuses it at its own depth
// bound, so Append fails and the log reads back with no entry (ADR 0027,
// "How it is read"; fail closed, AGENTS.md).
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

	d = &disk{}
	log = createLog(t, d)
	if err := log.Append([]journal.Entry{nestedInput(event.LivePayloadKeyDepth + 1)}); err == nil {
		t.Fatalf("depth %d: Append() took the group, want it refused", event.LivePayloadKeyDepth+1)
	}
	recovery, err := journal.RecoverLog(bytes.NewReader(d.durable))
	var damage *journal.LogDamageError
	if (err != nil && !errors.As(err, &damage)) || (err == nil && len(recovery.Entries) != 0) {
		t.Errorf("after the refused Append: entries %d, error %v; want no entry durable", len(recovery.Entries), err)
	}
}
