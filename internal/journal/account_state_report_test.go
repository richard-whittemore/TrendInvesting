package journal_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// A redelivered fill names its original input but adds no execution or
// refusal mark. The same state must survive exact replay (ADR 0030 §§2–4).
func checkRepeatedControl(t *testing.T) {
	steps := builderReport(t, "release")
	original := steps[2].in
	repeat := markedInput(t, steps[0].in, "last_sell", "redelivery", 4)
	repeat.Payload, repeat.PayloadHash = original.Payload, original.PayloadHash
	steps = append(steps, stateStep{in: repeat, repeatOf: original.ID})
	checkStateResume(t, steps, true, intact, intact)
}

func checkForeignMark(t *testing.T) {
	rejectForeignMark(t, false)
}

// An earlier group's valid refusal mark cannot explain this group's
// refusal, even if both errors have the same text (ADR 0030 §§2–3).
func rejectForeignMark(t *testing.T, resume bool) {
	steps := stateSteps(t, "quiet_first")
	base := steps[0].in
	steps[1] = refusalStep(t, base, "lifecycle", "earlier", "plain", 2)
	steps = append(steps, refusalStep(t, base, "lifecycle", "status", "plain", 3))
	rejectStateRelation(t, steps, resume, "report refusal decision ID mismatch", func(p *event.AccountStatePayload, prior []journal.Entry) {
		mark := prior[len(prior)-2].Envelope
		if mark.Type != event.InputRefusedEventType || mark.ID != "input-refused:earlier" {
			t.Fatal("expected the earlier committed refusal mark")
		}
		p.Report.RefusalDecisionID = &mark.ID
	})
}

func checkForeignMarkOnResume(t *testing.T) {
	rejectForeignMark(t, true)
}

func checkRefusalReferenceAfterBadStamp(t *testing.T) {
	steps := stateSteps(t, "quiet_first")
	step := refusalStep(t, steps[0].in, "lifecycle", "status", "plain", 2)
	steps[1] = step
	newStateRun(t, steps, true, intact).commit(t, steps, intact)

	r := newStateRun(t, steps, true, badTrailingStamp)
	r.commit(t, steps[:1], intact)
	out, err := r.Apply(t.Context(), step.in)
	if out != nil || !r.Failed() || !hasStampCause(err, "journal: emission 2 of event status cannot be journalled: ", "event source is required") {
		t.Fatalf("expected a stopped recorder at emission 2, got %d decisions and %v", len(out), err)
	}
	if strings.Contains(err.Error(), "report refusal decision ID mismatch") {
		t.Fatalf("valid refusal reference reported as mismatched: %v", err)
	}
	if strings.Contains(err.Error(), "has no valid") {
		t.Fatalf("valid refusal mark reported as missing: %v", err)
	}
	if !strings.Contains(err.Error(), "missing final strategy.account.state") {
		t.Fatalf("state before the stamp failure counted as final: %v", err)
	}
}

func checkFalseApplication(t *testing.T) {
	for _, kind := range []string{"lifecycle", "retirement", "clearance"} {
		t.Run(kind, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			steps = append(steps, refusalStep(t, steps[0].in, kind, kind, "plain", 3))
			rejectStateRelation(t, steps, false, "report claims applied on refusal", func(p *event.AccountStatePayload, _ []journal.Entry) {
				p.Report.Outcome, p.Report.RefusalDecisionID = "applied", nil
			})
		})
	}
}

// As in targetweight's conflicting execution control, the second fill
// reuses the execution ID with a different commission (ADR 0030 §§2–3).
func checkFalseRepeat(t *testing.T) {
	steps := stateSteps(t, "quiet_first")
	base := steps[0].in
	original := markedInput(t, base, "fill", "original", 2)
	steps[1] = stateStep{in: original}
	conflict := refusalStep(t, base, "fill", "conflict", "plain", 3)
	var fill event.TargetWeightFillPayload
	stateCheck(t, event.DecodeStrict(original.Payload, &fill))
	fill.Commission += 0.25
	in := conflict.in
	changed := stateEnvelope(t, in, in.ID, in.Type, in.SchemaVersion, fill)
	conflict.in.Payload, conflict.in.PayloadHash = changed.Payload, changed.PayloadHash
	steps = append(steps, conflict)
	rejectStateRelation(t, steps, false, "report claims repeated on refusal", func(p *event.AccountStatePayload, _ []journal.Entry) {
		p.Report.Outcome, p.Report.OriginalInputID, p.Report.RefusalDecisionID = "repeated", &original.ID, nil
	})
}

func checkFalseRefusal(t *testing.T) {
	steps := builderReport(t, "quiet")
	rejectStateRelation(t, steps, false, "report claims refusal on success", func(p *event.AccountStatePayload, _ []journal.Entry) {
		p.Report.Outcome, p.Report.RefusalDecisionID = "refused", new("input-refused:"+steps[2].in.ID)
	})
}
