package report_test

import (
	"encoding/json"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// retagFrom gives every record from index from on whose payload carries the
// test sales' alarm tag the tag in its place, so the page's sale is under
// another engagement than the incident's.
func (s *stream) retagFrom(from int, tag string) {
	s.t.Helper()
	for i := from; i < len(s.out); i++ {
		var p map[string]any
		if err := json.Unmarshal(s.out[i].Payload, &p); err != nil || p["tag"] != "alarm:u" {
			continue
		}
		p["tag"] = tag
		raw, err := json.Marshal(p)
		if err != nil {
			s.t.Fatal(err)
		}
		s.out[i].Payload, s.out[i].PayloadHash = raw, event.HashPayload(raw)
	}
}

// engagements are the tags other than the incident's a sale back to 98% can
// carry, and the record that starts each (risklimit.Gate.SaleTag): an urgent
// margin alarm's and an engaged kill switch's.
var engagements = map[string]struct {
	tag    string
	engage func(*stream)
}{
	"urgent alarm": {"margin-alarm:joint:alarm:m", func(s *stream) { s.marginAlarm(2, "m", event.MarginAlarmUrgent) }},
	"kill switch": {"kill-switch:9", func(s *stream) {
		s.add(event.KillSwitchEventType, event.KillSwitchSchemaVersion, "kill-switch:9", day(2),
			event.KillSwitchPayload{AccountID: "joint", AsOf: day(2), Engaged: true, Operator: "owner", Detail: "by hand"})
	}},
}

// TestABlockedHistoryOutranksEverySalesTag: once the incident's sale X is
// released and a listing U that could name it follows (X -> U), the operator
// tool refuses approval from the whole log, so every later sale page, whether
// its sale is tagged by an urgent margin alarm or by a kill switch engagement
// and not by the incident, ends with its fixed tail and invites no step
// before it (ADR 0019, amended 2026-10-17, reading 4; docs/manual/restart.md,
// "A listing that could name the sale"; fail closed, AGENTS.md).
func TestABlockedHistoryOutranksEverySalesTag(t *testing.T) {
	for kind, g := range engagements {
		for name, c := range salePages {
			for _, instance := range []string{"boost", ""} {
				t.Run(kind+"/"+name+"/"+instance, func(t *testing.T) {
					s := blockedHistory(t)
					if kind != "urgent alarm" || c.key != "margin-alarm:" {
						// An alarm's own page is that alarm's engagement.
						g.engage(s)
					}
					from := len(s.out)
					c.add(s)
					s.retagFrom(from, g.tag)
					if toolAddsTheFlag(t, s) {
						t.Fatal("setup: the tool reads the log")
					}
					for path, alerts := range readers(t, s, instance, c.paths...) {
						body := pageOn(t, alerts, c.key)
						if c.key == "venue-report-unread:" {
							segments := outcomeSegments(body)
							if len(segments) != 1 {
								t.Fatalf("%s: %d sale paragraphs, want one:\n%s", path, len(segments), body)
							}
							body = segments[0]
						}
						checkOnlyTail(t, path, body, tailOf(c, instance, "sale-1"))
					}
				})
			}
		}
	}
}

// TestABlockedHistoryOutranksTheTagOfAnUnreadReportsSale: on the journal path
// a fill the engine refused (the urgent "venue report ... not read" page) of
// a sale released after U under an alarm's or a kill switch's tag still gets
// only the refusal, with the orderRef check of the incident's earlier sale:
// the blocked history comes first, whatever the tag of the sale the report
// names (ADR 0019, amended 2026-10-17, reading 4; docs/manual/restart.md,
// "A listing that could name the sale").
func TestABlockedHistoryOutranksTheTagOfAnUnreadReportsSale(t *testing.T) {
	for kind, g := range engagements {
		for _, instance := range []string{"boost", ""} {
			t.Run(kind+"/"+instance, func(t *testing.T) {
				s := blockedHistory(t)
				g.engage(s)
				from := len(s.out)
				s.salePlanned(2, "sale-k")
				s.saleReleased(2, "sale-k", true)
				s.twFill(2, "fill:k", "sale-k", 5)
				s.markInput(2, "fill:k", event.FillEventType)
				s.retagFrom(from, g.tag)
				if toolAddsTheFlag(t, s) {
					t.Fatal("setup: the tool reads the log")
				}
				for path, alerts := range readers(t, s, instance, "journal", "dashboard") {
					segments := outcomeSegments(pageOn(t, alerts, "venue-report-unread:"))
					if len(segments) != 1 {
						t.Fatalf("%s: %d sale paragraphs, want one:\n%v", path, len(segments), segments)
					}
					checkOnlyTail(t, path, segments[0], refusal(instance, "sale-1"))
				}
			})
		}
	}
}
