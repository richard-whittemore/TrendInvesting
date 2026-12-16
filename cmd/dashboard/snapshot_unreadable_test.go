package main

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestDashboardListsAnUnreadableSnapshotUntilItIsRead: the page for a broker
// snapshot that could not read net liquidation is listed while it stands and
// no more once a later snapshot has read it (ADR 0019, "Alerting").
func TestDashboardListsAnUnreadableSnapshotUntilItIsRead(t *testing.T) {
	at := time.Date(2024, time.January, 3, 21, 0, 0, 0, time.UTC)
	snapshot := func(seq uint64, id string, at time.Time, net float64, unread ...string) journal.Entry {
		e := envelope(t, seq, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, id,
			event.BrokerSnapshotPayload{AccountID: "joint <b>", AsOf: at, NetLiquidation: net, ExcessLiquidity: 4000,
				Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: unread})
		return journal.Entry{Kind: journal.KindInput, Envelope: e}
	}
	missing := snapshot(4, "broker:1", at, 0, event.BrokerComponentNetLiquidation)
	for _, c := range []struct {
		name   string
		extra  []journal.Entry
		listed bool
	}{
		{"standing", []journal.Entry{missing}, true},
		{"read again", []journal.Entry{missing, snapshot(5, "broker:2", at.Add(24*time.Hour), 4000)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := writeJournalWith(t, t.TempDir(), c.extra...)
			rec := get(newHandlerFor([]string{path}, nil), http.MethodGet, "/")
			if got := strings.Contains(rec.Body.String(), "broker snapshot could not read net liquidation"); rec.Code != http.StatusOK || got != c.listed {
				t.Errorf("%s: status %d, listed %v, want %v", filepath.Base(path), rec.Code, got, c.listed)
			}
		})
	}
}
