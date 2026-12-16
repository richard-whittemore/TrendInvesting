package targetweight_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestTheReporterPagesOnceForAnIRAsFailedReadings: from the log the engine
// itself records, a run of readings after the close that could not stand for
// it is one page when it begins on an ordinary day, and is the withheld
// rebalance alone when it begins at January's last session
// (docs/manual/market-data.md, "When a failed reading pages you").
func TestTheReporterPagesOnceForAnIRAsFailedReadings(t *testing.T) {
	const why = "IBKR's executions could not be read in full"
	for name, c := range map[string]struct {
		failed []string
		want   []report.Kind
	}{
		"ordinary days":                 {[]string{"2025-01-28", "2025-01-29"}, []report.Kind{report.KindCloseReadingFailed}},
		"January's last session, later": {[]string{"2025-01-31", "2025-02-03"}, []report.Kind{report.KindRebalanceWithheld}},
	} {
		t.Run(name, func(t *testing.T) {
			late := map[string]bool{}
			for _, session := range c.failed {
				late[session] = true
			}
			// SPY's mark is fed after the broker snapshot instead, as the
			// adapter's batch orders them.
			marked := map[string]string{}
			for _, session := range momentumCalendar() {
				marked[session] = "SPY"
			}
			r := simulateMomentum(t, momentumOptions{lateSnapshot: late, noMark: marked, stopAfter: "2025-02-04",
				beforeClose: func(s *stream, session string) []event.Envelope {
					end := closeOf(session)
					p := event.BrokerSnapshotPayload{AccountID: iraAccount, AsOf: end, ReadAt: end.Add(time.Hour), AsOfClose: true, Unreadable: []string{},
						NetLiquidation: 10000, ReadNetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
					if late[session] {
						p.AsOf, p.AsOfClose, p.NotAsOfClose = p.ReadAt, false, why
					}
					return []event.Envelope{
						s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, "broker:"+session, p.AsOf, p),
						s.envelope(t, event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, "mark:SPY:"+session, end,
							event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: end, Price: 100, Source: event.AdapterIBKR}),
					}
				}})
			var log []event.Envelope
			for _, e := range r.entries {
				log = append(log, e.Envelope)
			}
			alerts, err := report.Alerts(log, "trad-ira")
			if err != nil {
				t.Fatal(err)
			}
			var got []report.Kind
			for _, a := range alerts {
				if a.Kind == report.KindCloseReadingFailed || a.Kind == report.KindRebalanceWithheld {
					got = append(got, a.Kind)
					if !strings.Contains(a.Body, why) || !strings.Contains(a.Body, "broker:"+c.failed[0]) {
						t.Errorf("the page does not state the first failed reading's reason: %s", a.Body)
					}
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("pages = %v, want %v", got, c.want)
			}
		})
	}
}

// TestTheEngineRefusesAReadingNoLaterThanAFailedOne: after a failed reading
// stamped later than the next session's close, the engine refuses a reading
// as of that close, its account snapshot and its broker snapshot alike, so
// it ends no run of failures; the next session's, which the engine takes,
// does.
func TestTheEngineRefusesAReadingNoLaterThanAFailedOne(t *testing.T) {
	const failed, next, after = "2025-01-28", "2025-01-29", "2025-01-30"
	readAt := closeOf(next).Add(time.Hour)
	settled := 10000.0
	marked := map[string]string{}
	for _, session := range momentumCalendar() {
		marked[session] = "SPY"
	}
	for stop, ended := range map[string]bool{next: false, after: true} {
		r := simulateMomentum(t, momentumOptions{noSnapshot: map[string]bool{failed: true}, noMark: marked, stopAfter: stop,
			refusals: map[string]string{"snapshot:" + next: "does not follow the last", "broker:" + next: "does not follow the last"},
			beforeClose: func(s *stream, session string) []event.Envelope {
				end := closeOf(session)
				p := event.BrokerSnapshotPayload{AccountID: iraAccount, AsOf: end, ReadAt: end.Add(time.Hour), AsOfClose: true, Unreadable: []string{},
					NetLiquidation: 10000, ReadNetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
				var in []event.Envelope
				if session == failed {
					p.AsOf, p.ReadAt, p.AsOfClose, p.NotAsOfClose = readAt, readAt, false, "read after the next close"
					in = append(in, s.envelope(t, event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, "snapshot:"+session, readAt, event.AccountCashSnapshotPayload{
						AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: iraAccount, AsOf: readAt, Currency: "USD", NetLiquidation: 10000},
						TotalCash:                       10000, SettledCash: &settled}))
				}
				return append(in,
					s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, "broker:"+session, p.AsOf, p),
					s.envelope(t, event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, "mark:SPY:"+session, end,
						event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: end, Price: 100, Source: event.AdapterIBKR}))
			}})
		var log []event.Envelope
		for _, e := range r.entries {
			log = append(log, e.Envelope)
		}
		if !slices.ContainsFunc(log, func(e event.Envelope) bool { return e.ID == "broker:"+next }) {
			t.Fatalf("the log does not keep the refused reading, so this tests nothing of it")
		}
		alerts, err := report.Alerts(log, "trad-ira")
		if err != nil {
			t.Fatal(err)
		}
		pages := slices.DeleteFunc(alerts, func(a report.Alert) bool { return a.Kind != report.KindCloseReadingFailed })
		if len(pages) != 1 || pages[0].History != ended || ended != strings.Contains(pages[0].Body, "broker:"+after) {
			t.Errorf("through %s: pages = %+v, want one, ended %v", stop, pages, ended)
		}
	}
}
