package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestDashboardListsAFailedReadingUntilOneStandsForTheClose: the IRA's page
// for a reading after the close that could not stand for it is listed while
// the run of failures lasts, and no more once a reading stands (ADR 0019,
// "Alerting").
func TestDashboardListsAFailedReadingUntilOneStandsForTheClose(t *testing.T) {
	entries := iraEntries(t, "trad-ira")[:1]
	start := entries[0].Envelope.EventTime
	settled, latest := 4000.0, start
	for n, c := range []struct {
		why    string
		listed bool
	}{{"IBKR's executions could not be read in full", true}, {"", false}} {
		end := start.Add(time.Duration(n+1) * 24 * time.Hour)
		asOf, readAt := end, end.Add(12*time.Hour)
		if c.why != "" {
			asOf = readAt
		}
		id := "broker:" + end.Format(time.DateOnly)
		add := func(typ string, version uint32, id string, at time.Time, p any) {
			if at.After(latest) {
				latest = at
			}
			entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: iraEnvelope(t, uint64(len(entries)+1), typ, version, id, at, p)})
		}
		add(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, id+":account.snapshot", asOf, event.AccountCashSnapshotPayload{
			AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: "trad-ira", AsOf: asOf, Currency: "USD", NetLiquidation: 4000},
			TotalCash:                       4000, SettledCash: &settled})
		add(event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, id, asOf, event.BrokerSnapshotPayload{
			AccountID: "trad-ira", AsOf: asOf, ReadAt: readAt, AsOfClose: c.why == "", NotAsOfClose: c.why, NetLiquidation: 4000, ReadNetLiquidation: 4000,
			Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}})
		add(event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, id+":mark", end, event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: end, Price: 100, Source: "test"})
		add(event.SessionClosedEventType, event.SessionClosedSchemaVersion, id+":close", end, event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"SPY"}})
		path := filepath.Join(t.TempDir(), "trad-ira.journal")
		var buf bytes.Buffer
		if err := journal.Write(&buf, journal.NewHeader("h", "v", start, latest), entries); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := get(newHandlerFor([]string{path}, nil), http.MethodGet, "/")
		// The JSON states the latest closed session's own check, though the
		// log's latest event, a failed reading, is dated the day after.
		want := []string{`"CashSession":"` + end.Format(time.DateOnly) + `"`, `"CashChecked":true,"CashUnchecked":false,"CashUncheckedReason":""`}
		if c.why != "" {
			want[1] = `"CashChecked":false,"CashUnchecked":true,"CashUncheckedReason":"` + c.why + `"`
		}
		body := strings.ReplaceAll(get(newHandlerFor([]string{path}, nil), http.MethodGet, "/api/summary.json").Body.String(), `\u0027`, "'")
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("session %d: the JSON lacks %s:\n%s", n, w, body)
			}
		}
		if got := strings.Contains(rec.Body.String(), "reading after the close could not stand for the close"); rec.Code != http.StatusOK || got != c.listed {
			t.Errorf("session %d: status %d, listed %v, want %v", n, rec.Code, got, c.listed)
		}
	}
}
