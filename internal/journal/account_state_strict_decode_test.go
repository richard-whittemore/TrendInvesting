package journal_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// Required keys must occur exactly once, even when their value is null.
// Only the original bytes distinguish these states from their intact
// controls (ADR 0030 §§2, 4).
func TestStateRecordingStrictDecode(t *testing.T) {
	for _, tc := range []struct {
		name, fixture string
		from, to      string
		detail        string
		duplicate     string
	}{
		{
			name: "required_nullable_missing", fixture: "release_after_state",
			from:   `,"report":null`,
			detail: "account state.report is required",
		},
		{
			name: "nested_nullable_missing", fixture: "release",
			from: `"approval_disposition":"dry","accepted_approval_id":null`, to: `"approval_disposition":"dry"`,
			detail: "account state.start.accepted_approval_id is required",
		},
		{
			name: "duplicate_key", fixture: "release_after_state",
			from: `"report":null`, to: `"report":null,"report":null`,
			detail: "account state.report: unknown or repeated key", duplicate: "report",
		},
		{
			name: "nested_duplicate_key", fixture: "release",
			from: `"approval_disposition":"dry","accepted_approval_id":null`, to: `"approval_disposition":"dry","accepted_approval_id":null,"accepted_approval_id":null`,
			detail: "account state.start.accepted_approval_id: unknown or repeated key", duplicate: "accepted_approval_id",
		},
	} {
		t.Run("conclusion/decode/"+tc.name, func(t *testing.T) {
			steps := stateSteps(t, tc.fixture)
			last := len(steps) - 1
			step := steps[last]
			in := step.in
			control, decisions := stateReleaseControl(t, steps)
			state := &decisions[1]
			changeStateKeys(t, state, tc.from, tc.to)

			// Read refuses the whole journal on a repeated key. Build the
			// expected bytes from the intact recording, changing only the
			// last payload and its hashes (ADR 0017, ADR 0030 §4).
			h, err := control.Header(in.ConfigurationHash, in.StrategyVersion)
			stateCheck(t, err)
			var wantJournal []byte
			if tc.duplicate != "" {
				var buf bytes.Buffer
				stateCheck(t, control.WriteJournal(&buf, h))
				_, records := readBack(t, buf.Bytes())
				final := &records[len(records)-1].Envelope
				final.Payload, final.PayloadHash = state.Payload, state.PayloadHash
				wantJournal = rechainJournal(t, h, records)
			}

			// Supply the complete pair as the prefix and suppress the stub's
			// extra final state. The recorder still stamps both decisions.
			steps[last].prefix = decisions
			location := fmt.Sprintf("journal: event %s at input %d cannot decode strategy.account.state at emission 1: ", in.ID, in.Sequence)
			for _, path := range []string{"recorder", "engine"} {
				t.Run(path, func(t *testing.T) {
					r := newStateRun(t, steps, true, dropState)
					r.commit(t, steps[:last], intact)
					before, prior := r.snapshot(t), r.Entries()
					group := expectedGroup(step, prior, decisions)
					for _, e := range group {
						stateCheck(t, e.Envelope.Validate())
					}
					bad := group[2].Envelope
					if _, err := event.DecodeAccountState(bad.Payload, bad.SchemaVersion); err == nil || err.Error() != tc.detail {
						t.Fatalf("expected only %q, got %v", tc.detail, err)
					}
					held := joined(prior, group)
					next := in
					next.ID, next.Sequence = "next", in.Sequence+1
					for attempt, input := range []event.Envelope{in, in, next} {
						stateCheck(t, input.Validate())
						apply := r.Apply
						if attempt == 0 && path == "engine" {
							apply = r.through.Apply
						}
						input.Payload = bytes.Clone(input.Payload)
						out, err := apply(t.Context(), input)
						if attempt == 0 {
							if !reflect.DeepEqual(r.emitted, decisions) {
								t.Fatal("handler did not emit the altered pair")
							}
							input.Payload[0] = '!'
							for _, d := range r.emitted {
								d.Payload[0] = '!'
							}
						}
						checkStateCause(t, step, err, intact)
						r.NoteSent(input.ID, 100+input.Sequence)
						_, committed := r.Committed(in.ID)
						_, advanced := r.Committed(next.ID)
						if out != nil || !r.Failed() || committed || advanced || !hasStampCause(err, location, tc.detail) {
							t.Fatalf("attempt %d: released=%d failed=%t committed=%t next=%t err=%v, want %s%s",
								attempt, len(out), r.Failed(), committed, advanced, err, location, tc.detail)
						}
						if r.calls != len(steps) || !reflect.DeepEqual(r.snapshot(t), before) {
							t.Fatalf("attempt %d changed handler count or durable history", attempt)
						}
						if tc.duplicate == "" {
							r.checkJournal(t, held)
							continue
						}

						assertEntries(t, r.Entries(), held)
						var buf bytes.Buffer
						stateCheck(t, r.WriteJournal(&buf, h))
						if !bytes.Equal(buf.Bytes(), wantJournal) {
							t.Fatal("journal changed the evidence for the repeated key")
						}
						_, records, err := journal.Read(&buf)
						repeated := wantRepeated(t, err)
						if repeated.Key != tc.duplicate || repeated.Line != len(held)+1 || len(records) != 0 {
							t.Fatalf("Read returned %d records and %v, want repeated %s in the final state", len(records), err, tc.duplicate)
						}
					}
				})
			}
		})
	}
}

// stateReleaseControl commits an intact run and returns a copy of its
// final emissions for a single change before stamping (ADR 0030 §§1, 4).
func stateReleaseControl(t *testing.T, steps []stateStep) (*stateRun, []event.Envelope) {
	t.Helper()
	control := newStateRun(t, steps, true, intact)
	control.commit(t, steps, intact)
	decisions := slices.Clone(control.emitted)
	if len(decisions) != 2 || decisions[0].Type != event.OrderReleasedEventType || decisions[1].Type != event.AccountStateEventType {
		t.Fatal("expected a release followed by account state")
	}
	return control, decisions
}

// changeStateKeys alters the JSON while preserving the values that ordinary
// decoding and validation see (ADR 0030 §§2, 4).
func changeStateKeys(t *testing.T, state *event.Envelope, from, to string) {
	t.Helper()
	original, err := event.DecodeAccountState(state.Payload, state.SchemaVersion)
	stateCheck(t, err)
	if bytes.Count(state.Payload, []byte(from)) != 1 {
		t.Fatalf("expected exactly one %s in the intact state", from)
	}
	state.Payload = bytes.Replace(state.Payload, []byte(from), []byte(to), 1)
	state.PayloadHash = event.HashPayload(state.Payload)
	var ordinary event.AccountStatePayload
	stateCheck(t, json.Unmarshal(state.Payload, &ordinary))
	stateCheck(t, ordinary.Validate())
	if !reflect.DeepEqual(ordinary, original) {
		t.Fatal("mutation changed the decoded values")
	}
}
