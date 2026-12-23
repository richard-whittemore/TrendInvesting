package report_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// refuseRetirement records the engine's refusal mark of the retirement of o,
// beside it (strategy.input.refused; docs/manual/engine.md, "A venue report
// the engine refuses").
func (s *stream) refuseRetirement(o event.OrderReleasedPayload, at time.Time, version uint32) {
	s.add(event.InputRefusedEventType, version, "input-refused:retired:"+o.ClientOrderID, at,
		event.InputRefusedPayload{InputID: "retired:" + o.ClientOrderID, InputType: event.OrderRetiredEventType, Reason: markedReason})
}

// TestARetirementTheEngineMarksRefusedNeverRetiresTheOrder: the log keeps a
// retirement the engine refused, with its mark beside it. The order may be
// working at IBKR, so the summary keeps "send requested" on the day of the
// retirement, whether it is the release's day or a later one, and on no day
// says it was retired (fail closed, AGENTS.md; journal.Refusals).
func TestARetirementTheEngineMarksRefusedNeverRetiresTheOrder(t *testing.T) {
	const released = "tw-a buy 9 SPY limit 101.00: released (send requested)\n"
	for name, later := range map[string]bool{"same day": false, "later day": true} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.decided(0, 0.98)
			o := s.toSend(0, "tw-a")
			at := day(0).Add(time.Minute)
			if later {
				at = day(1)
			}
			s.retired(sessionOver(o, at))
			s.refuseRetirement(o, at, event.InputRefusedSchemaVersion)
			for _, date := range []string{"2024-01-02", "2024-01-03"} {
				got, text := summaryText(t, s, date)
				if contains(text, "retired without being sent") {
					t.Errorf("%s: a refused retirement retired the order:\n%s", date, text)
				}
				if date == at.Format(time.DateOnly) && date == "2024-01-02" && !contains(text, released) {
					t.Errorf("%s: the order is not still released:\n%s", date, text)
				}
				for _, line := range got.Orders {
					if line.ClientOrderID == "tw-a" && line.Status != report.OrderReleased {
						t.Errorf("%s: line %+v", date, line)
					}
				}
			}
		})
	}
}

// TestAProcessingFailureBesideARetirementNeverRetiresTheOrder: a mark that
// says the run failed on the retirement leaves the log's state unknown, so the
// order is never called retired (journal.ErrProcessingFailed).
func TestAProcessingFailureBesideARetirementNeverRetiresTheOrder(t *testing.T) {
	s := newStream(t)
	s.decided(0, 0.98)
	o := s.toSend(0, "tw-a")
	at := day(0).Add(time.Minute)
	s.retired(sessionOver(o, at))
	s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:retired:tw-a", at,
		event.InputProcessingFailedPayload{InputID: "retired:tw-a", InputType: event.OrderRetiredEventType, Outcome: event.OutcomeProcessingFailed, Reason: markedReason})
	if _, text := summaryText(t, s, "2024-01-02"); contains(text, "retired without being sent") {
		t.Errorf("a failed retirement retired the order:\n%s", text)
	}
}

// TestAMarkNamingAnotherInputNeverLetsARetirementStand: a refusal mark beside
// the retirement that names some other input is a record the summary cannot
// read, so the order is never called retired on its strength.
func TestAMarkNamingAnotherInputNeverLetsARetirementStand(t *testing.T) {
	s := newStream(t)
	s.decided(0, 0.98)
	o := s.toSend(0, "tw-a")
	at := day(0).Add(time.Minute)
	s.retired(sessionOver(o, at))
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:another", at,
		event.InputRefusedPayload{InputID: "another", InputType: event.OrderRetiredEventType, Reason: markedReason})
	if _, text := summaryText(t, s, "2024-01-02"); contains(text, "retired without being sent") {
		t.Errorf("a retirement beside a foreign mark retired the order:\n%s", text)
	}
}

// TestARefusedThenAcceptedRetirementRetiresOnTheAcceptedDay: only the
// retirement the engine applies ends the order, so the refused one's day keeps
// "send requested", and the accepted one's day lists it retired, once, and a
// second pass over the same log says the same (a replay counts nothing twice).
func TestARefusedThenAcceptedRetirementRetiresOnTheAcceptedDay(t *testing.T) {
	s := newStream(t)
	s.decided(0, 0.98)
	o := s.toSend(0, "tw-a")
	at := day(0).Add(time.Minute)
	s.retired(sessionOver(o, at))
	s.refuseRetirement(o, at, event.InputRefusedSchemaVersion)
	p := sessionOver(o, day(1))
	s.add(event.OrderRetiredEventType, p.SchemaVersion(), "retired again", day(1), p)
	for pass := 0; pass < 2; pass++ {
		if _, text := summaryText(t, s, "2024-01-02"); contains(text, "retired without being sent") {
			t.Errorf("pass %d: the refused retirement's day calls it retired:\n%s", pass, text)
		}
		got, text := summaryText(t, s, "2024-01-03")
		if !contains(text, "tw-a buy 9 SPY limit 101.00: retired without being sent (session over)\n") || len(got.Orders) != 1 {
			t.Errorf("pass %d: the accepted retirement's day:\n%s", pass, text)
		}
	}
}
