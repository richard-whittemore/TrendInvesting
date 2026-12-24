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
// working at IBKR, so the release's day keeps "send requested", a later day
// adds no line for it, and no day says it was retired, whether the refused
// retirement is on the release's day or a later one (fail closed, AGENTS.md;
// journal.Refusals).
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
				if date == "2024-01-02" && !contains(text, released) {
					t.Errorf("%s: the order is not still released:\n%s", date, text)
				}
				for _, line := range got.Orders {
					if line.ClientOrderID == "tw-a" && (date != "2024-01-02" || line.Status != report.OrderReleased) {
						t.Errorf("%s: line %+v", date, line)
					}
				}
				if got.RetirementsNotRead != "" {
					t.Errorf("%s: a mark that reads is named as not read: %q", date, got.RetirementsNotRead)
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
// read, so the order is never called retired on its strength (fail closed,
// AGENTS.md; journal.Refusals).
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
// second pass over the same log says the same (a replay counts nothing twice;
// manual, "Reading the figures").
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

// TestADamagedMarkIsNamedBesideTheOrdersItHides: a mark the summary cannot
// read (here a processing failure on one order's retirement) refuses the
// whole log's retirements. On the release's day both orders show as
// released; on the later day of another order's genuine retirement that
// order, released the day before, is not listed at all. The summary names
// the unread retirements beside its orders on both days, instead of letting
// a retired order read as possibly at IBKR, or vanish, with nothing said
// (fail closed, AGENTS.md; manual, "Reading the figures").
func TestADamagedMarkIsNamedBesideTheOrdersItHides(t *testing.T) {
	s := newStream(t)
	s.decided(0, 0.98)
	a := s.toSend(0, "tw-a")
	b := s.toSend(0, "tw-b")
	at := day(0).Add(time.Minute)
	s.retired(sessionOver(a, at))
	s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:retired:tw-a", at,
		event.InputProcessingFailedPayload{InputID: "retired:tw-a", InputType: event.OrderRetiredEventType, Outcome: event.OutcomeProcessingFailed, Reason: markedReason})
	s.retired(sessionOver(b, day(1)))
	for _, date := range []string{"2024-01-02", "2024-01-03"} {
		got, text := summaryText(t, s, date)
		if got.RetirementsNotRead == "" {
			t.Errorf("%s: the damaged mark is not named: %+v", date, got)
		}
		if !contains(text, "Retirements not read: ") {
			t.Errorf("%s: the text does not name the unread retirements:\n%s", date, text)
		}
		if contains(text, "retired without being sent") {
			t.Errorf("%s: an order is called retired from a log whose marks do not read:\n%s", date, text)
		}
		if !contains(text, "; an order retired today may show as released or not be listed: check IBKR\n") {
			t.Errorf("%s: the warning does not say a retired order may be missing:\n%s", date, text)
		}
	}
	_, text := summaryText(t, s, "2024-01-02")
	for _, id := range []string{"tw-a", "tw-b"} {
		if !contains(text, id+" buy 9 SPY limit 101.00: released (send requested)\n") {
			t.Errorf("the release's day does not show %s as released:\n%s", id, text)
		}
	}
	// tw-b's own retirement day lists no line for it: only an applied
	// retirement adds an earlier day's order (markRetired).
	if got, text := summaryText(t, s, "2024-01-03"); len(got.Orders) != 0 || !contains(text, "Orders:\n  none\n") {
		t.Errorf("tw-b's retirement day lists an order from a log whose marks do not read:\n%s", text)
	}
	// A day with no retirement names nothing.
	if got, _ := summaryText(t, s, "2024-01-04"); got.RetirementsNotRead != "" {
		t.Errorf("a day with no retirement names one: %q", got.RetirementsNotRead)
	}
}
