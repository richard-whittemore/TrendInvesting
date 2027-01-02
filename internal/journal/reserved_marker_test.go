package journal_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A readable reserved refusal leaves no group. An unread root can leave
// live evidence under account-state checks, never a durable commit
// (ADR 0030 §§3–4, docs/manual/engine.md, "Apply error inspection").
func TestLiveReservedMarkerOtherRefusalsStayUncommitted(t *testing.T) {
	const marker = "(PANIC=synthetic"
	steps := stateSteps(t, "quiet_first")
	bar := steps[1].in
	fill := markedInput(t, steps[0].in, "fill", "fill", 2)
	ambiguous := fill
	ambiguous.ID += marker
	ambiguous.Payload = []byte(`{"fill_id":"a","fill_id":"b"}`)
	ambiguous.PayloadHash = event.HashPayload(ambiguous.Payload)
	cause := event.RefuseAmbiguousPayload(ambiguous.Type, ambiguous.Payload)
	if cause == nil {
		t.Fatal("expected a repeated fill key")
	}
	reason := errors.New("synthetic refusal " + marker)
	unread := bar
	unread.ID += marker
	for _, tc := range []struct {
		name string
		in   event.Envelope
		err  error
	}{
		{"bar", bar, reason},
		{"ordinary fill", fill, reason},
		{"ambiguous fill", ambiguous, &event.ProcessingFailedError{InputID: ambiguous.ID, InputType: ambiguous.Type, Refused: true, Err: cause}},
		{"unmarked failure", bar, &event.ProcessingFailedError{InputID: bar.ID, InputType: bar.Type, Err: reason}},
		{"unread root", unread, namedWrap{emptyChain(100)}},
	} {
		for _, writer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/writer=%t", tc.name, writer), func(t *testing.T) {
				step := stateStep{in: tc.in, err: tc.err}
				if event.RecordsRefusal(tc.in.Type) {
					step.prefix = []event.Envelope{conclusionMark(t, tc.in, 1, tc.in.Type, tc.err.Error())}
				}
				fault := dropState
				if writer {
					fault = intact
				}
				r := newStateRun(t, []stateStep{steps[0], step}, writer, fault)
				r.commit(t, steps[:1], intact)
				prior := r.Entries()
				out, err := r.through.Apply(t.Context(), tc.in)
				if _, ok := r.Committed(tc.in.ID); ok || err == nil || !r.Failed() || len(out) != 0 {
					t.Fatalf("committed=%t failed=%t released=%d error=%v", ok, r.Failed(), len(out), err)
				}
				r.checkLog(t, prior)
				want := "reserved panic diagnostic"
				if tc.name == "unread root" {
					want = "inspection depth"
					if writer {
						prior = append(prior, expectedGroup(step, prior, r.emitted)...)
					}
				}
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("got %v, want %q", err, want)
				}
				assertEntries(t, r.Entries(), prior)
			})
		}
	}
}

// With no refusal to format, the marker cannot prevent decision release
// or byte-for-byte replay of a crash log (ADR 0027 §§4, 6).
func TestReservedMarkerInAcceptedInputCommitsAndResumes(t *testing.T) {
	const marker = "(PANIC=synthetic"
	for _, location := range []string{"ID", "payload"} {
		t.Run(location, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			in := markedInput(t, steps[0].in, "fill", "fill", 2)
			if location == "ID" {
				in.ID += marker
			} else {
				var fill event.TargetWeightFillPayload
				stateCheck(t, event.DecodeStrict(in.Payload, &fill))
				fill.FillID += marker
				in = stateEnvelope(t, in, in.ID, in.Type, in.SchemaVersion, fill)
				in.Source, in.Sequence = "adapter", 2
			}
			steps[1] = stateStep{in: in}
			for _, writer := range []bool{false, true} {
				checkStateResume(t, steps, writer, intact, intact)
			}
		})
	}
}
