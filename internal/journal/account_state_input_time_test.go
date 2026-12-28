package journal_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// Agreement between the payload and envelope cannot replace agreement
// with the recorded input sequence (ADR 0030 §2).
func checkConsistentWrongPair(t *testing.T) {
	checkStateReplacement(t, "input sequence", wrongInputPair(t))
}

func wrongInputPair(t *testing.T) func(*event.Envelope) {
	return func(d *event.Envelope) {
		changeRunState(t, d, func(p *event.AccountStatePayload) { p.InputSequence = 4 })
		d.ID = "account-state:4"
	}
}

// Both times identify instants, independent of the offset used to
// express them (ADR 0030 §2, event.CanonicalEnvelopeBytes).
func checkStateInputTime(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		change      func(*event.Envelope)
	}{
		{"a1", "event time", func(d *event.Envelope) { d.EventTime = d.EventTime.Add(time.Nanosecond) }},
		{"a2", "event time", func(d *event.Envelope) { d.EventTime = d.EventTime.Add(-time.Second) }},
		{"b1", "recorded at", func(d *event.Envelope) { d.RecordedAt = d.RecordedAt.Add(time.Nanosecond) }},
		{"b2", "recorded at", func(d *event.Envelope) { d.RecordedAt = d.RecordedAt.Add(-time.Second) }},
		{"intact", "", func(d *event.Envelope) {
			d.EventTime = d.EventTime.In(time.FixedZone("east", 2*3600))
			d.RecordedAt = d.RecordedAt.In(time.FixedZone("west", -5*3600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkStateReplacement(t, tc.field, tc.change)
		})
	}
}

// Supply the release and replacement together, suppressing the stub's
// extra state. Only a faulty source needs to opt out (ADR 0030 §§1–2).
func stateReplacementSource(t *testing.T, steps []stateStep, optIn bool, change func(*event.Envelope)) (source *stateRun, prior, group []journal.Entry) {
	t.Helper()
	step := steps[2]
	control, decisions := stateReleaseControl(t, steps)
	recorded := control.Entries()
	prior = recorded[:len(recorded)-1-len(decisions)]
	if decisions[1].ID != "account-state:3" {
		t.Fatal("expected a release followed by input 3's state")
	}
	change(&decisions[1])
	group = expectedGroup(step, prior, decisions)
	for _, entry := range group {
		d := entry.Envelope
		stateCheck(t, d.Validate())
		if d.Type == event.AccountStateEventType {
			_, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			stateCheck(t, err)
		}
	}

	steps[2].prefix = decisions
	source = newStateRun(t, steps, optIn, dropState)
	source.commit(t, steps, dropState)
	assertEntries(t, source.Entries(), joined(prior, group))
	return source, prior, group
}

func checkStateReplacement(t *testing.T, mismatch string, change func(*event.Envelope)) {
	t.Helper()
	steps := stateSteps(t, "release_after_state")
	source, prior, group := stateReplacementSource(t, steps, mismatch == "", change)
	step := steps[2]
	if mismatch == "" {
		wantGroup := joined(prior, group)
		source.checkState(t, step, group[2].Envelope, prior)
		dest := newStateRun(t, steps, true, dropState)
		_, _, _, err := resumeStateRun(t, source, dest, step)
		stateCheck(t, err)
		dest.checkLog(t, wantGroup)
		dest.checkJournal(t, wantGroup)
		return
	}
	want := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission 1: %s mismatch",
		step.in.ID, step.in.Sequence, mismatch)
	diagnostic := func(err error, _ string) bool { return hasStampCause(err, "", want) }
	source.checkRejectedEmissions(t, steps, dropState, step.prefix, prior, group, matchingPrefix, diagnostic, want)
}
