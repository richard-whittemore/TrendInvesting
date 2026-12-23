package report_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const kindSnapshotRecordUnread = report.Kind("snapshot-record-unread")

// unknownComponent is a name no version of a broker snapshot lists.
const unknownComponent = "synthetic-component"

func unreadRecordPages(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	return ofKind(alertsOf(t, s), kindSnapshotRecordUnread)
}

func TestMarkedSnapshotPageSaysTheEngineStopped(t *testing.T) {
	s := newStream(t)
	s.fullSnapshot("joint", 1, unknownComponent)
	in := s.out[len(s.out)-1]
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:"+in.ID, day(1),
		event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: "private detail"})
	got := unreadRecordPages(t, s)
	if len(got) != 1 {
		t.Fatalf("got %d pages, want one", len(got))
	}
	for _, text := range []string{got[0].Body, got[0].PublicBody} {
		if !strings.Contains(text, "marked the snapshot refused and stopped") || !strings.Contains(text, "no sale back to 98%") ||
			strings.Contains(text, "earlier snapshot") || strings.Contains(text, "log does not say") || strings.Contains(text, "private detail") {
			t.Errorf("incorrect page for a marked refusal: %s", text)
		}
	}
}

// TestABrokerSnapshotRecordThatCannotBeReadPages: whatever keeps the record
// from being read, it is one urgent capital-safety page that names the record
// (ADR 0015; ADR 0019, "Alerting").
func TestABrokerSnapshotRecordThatCannotBeReadPages(t *testing.T) {
	whole := event.BrokerSnapshotPayload{AccountID: "joint", AsOf: day(1), NetLiquidation: 10000, ExcessLiquidity: 6000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	unstated := whole
	unstated.OpenOrders = nil
	unknown := whole
	unknown.Unreadable = []string{unknownComponent}
	nameless := whole
	nameless.AccountID = ""
	other := unknown
	other.AccountID = "other"
	for _, c := range []struct {
		name    string
		version uint32
		payload any
	}{
		{"an unknown unreadable value", event.BrokerSnapshotSchemaVersion, unknown},
		{"a version this build does not read", 99, whole},
		{"version 2 without its read time", event.BrokerSnapshotReadAtVersion, whole},
		{"open orders neither stated nor marked", event.BrokerSnapshotSchemaVersion, unstated},
		{"a payload of another shape", event.BrokerSnapshotSchemaVersion, json.RawMessage(`["synthetic"]`)},
		{"a null payload", event.BrokerSnapshotSchemaVersion, nil},
		{"no account named", event.BrokerSnapshotSchemaVersion, nameless},
		{"another account named, in a record that does not read", event.BrokerSnapshotSchemaVersion, other},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStream(t)
			s.fullSnapshot("joint", 0)
			s.add(event.BrokerSnapshotEventType, c.version, "broker:synthetic", day(1), c.payload)
			got := unreadRecordPages(t, s)
			if len(got) != 1 {
				t.Fatalf("pages = %+v, want one", got)
			}
			a := got[0]
			if a.Title != "joint: broker snapshot record could not be read" || a.AccountID != "joint" || a.Severity != report.Urgent || a.Class(false) != report.CapitalSafety ||
				a.Attention() != report.ActionNeeded || a.Repeat || a.History || !a.Standing || !a.At.Equal(day(1)) {
				t.Errorf("page = %+v, want the urgent capital-safety page, once, still standing", a)
			}
			if !strings.Contains(a.Body, "broker:synthetic") || !strings.Contains(a.Body, day(1).Format(time.RFC3339)) {
				t.Errorf("the page does not name the record: %s", a.Body)
			}
			_, reason, ok := strings.Cut(a.Body, "Why it does not read: ")
			if !ok || reason == "" || strings.Contains(a.PublicBody, "Why it does not read: ") || !strings.Contains(a.PublicBody, "broker:synthetic") {
				t.Errorf("the reason belongs in the private text alone: %s\npublic: %s", a.Body, a.PublicBody)
			}
			for _, part := range strings.Split(strings.TrimSuffix(reason, "."), "; ") {
				if strings.Contains(a.PublicBody, part) {
					t.Errorf("the public text states the reason %q: %s", part, a.PublicBody)
				}
			}
			// A refused input stops the adapter and stays pending until a
			// person settles it (docs/manual/ibkr-adapter.md, "Every stop,
			// and the command that settles it").
			for _, text := range []string{a.Body, a.PublicBody} {
				for _, want := range []string{"the adapter has stopped", "pending file", "every start stops again until a person has settled it", "docs/manual/ibkr-adapter.md", "Every stop, and the command that settles it", `"the engine refused the input"`, "fresh run", `"awaits its reply from an earlier engine run"`} {
					if !strings.Contains(text, want) {
						t.Errorf("the page does not say %q: %s", want, text)
					}
				}
			}
			if do := report.WhatToDo(a.Title); !strings.Contains(do, `"the engine refused the input"`) || !strings.Contains(do, `"awaits its reply from an earlier engine run"`) {
				t.Errorf("the short instruction does not name the row that settles the stop: %s", do)
			}
			if report.WhatToDo(a.Title) == report.WhatToDo("no such title") {
				t.Errorf("no short instruction for %q", a.Title)
			}
			if got := unreadablePages(t, s); len(got) != 0 {
				t.Errorf("a record that does not read also paged for its values: %+v", got)
			}
		})
	}
}

// TestALogWhoseBrokerSnapshotsAllReadRaisesNoUnreadRecordPage: every version
// the adapter writes is read, one with a value it marks unreadable included.
func TestALogWhoseBrokerSnapshotsAllReadRaisesNoUnreadRecordPage(t *testing.T) {
	s := newStream(t)
	if got := unreadRecordPages(t, s); len(got) != 0 {
		t.Fatalf("pages with no snapshot = %+v, want none", got)
	}
	s.fullSnapshot("joint", 0)
	s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
	s.fullSnapshot("other", 2)
	for n, version := range []uint32{event.BrokerSnapshotReadAtVersion, event.BrokerSnapshotFractionalVersion} {
		p := event.BrokerSnapshotPayload{AccountID: "joint", AsOf: day(3 + n), ReadAt: day(3 + n), NotAsOfClose: "synthetic", NetLiquidation: 10000, ReadNetLiquidation: 10000,
			ExcessLiquidity: 6000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
		if version == event.BrokerSnapshotFractionalVersion {
			p.QuantityScale = event.FractionalQuantityScale
		}
		s.add(event.BrokerSnapshotEventType, version, fmt.Sprintf("broker:v%d", version), day(3+n), p)
	}
	if got := unreadRecordPages(t, s); len(got) != 0 {
		t.Errorf("pages = %+v, want none", got)
	}
}

// TestARunOfUnreadRecordsPagesOnceAndEndsWhenOneReads: records in a row that
// do not read are one incident, whose page later ones leave unchanged; one
// that reads ends it, and a later one that does not is another, under its own
// key even when the same record is delivered again.
func TestARunOfUnreadRecordsPagesOnceAndEndsWhenOneReads(t *testing.T) {
	for _, redelivered := range []bool{false, true} {
		t.Run(fmt.Sprintf("redelivered %v", redelivered), func(t *testing.T) {
			s := newStream(t)
			s.fullSnapshot("joint", 0, unknownComponent)
			firstID := s.out[len(s.out)-1].ID
			first := unreadRecordPages(t, s)
			if len(first) != 1 {
				t.Fatalf("pages = %+v, want one", first)
			}
			s.fullSnapshot("joint", 1, unknownComponent)
			s.bar(1, "SPY", 100)
			s.fullSnapshot("joint", 2, unknownComponent)
			if got := unreadRecordPages(t, s); !slices.Equal(got, first) {
				t.Fatalf("further records changed the page: %+v", got)
			}
			s.fullSnapshot("joint", 3)
			got := unreadRecordPages(t, s)
			if len(got) != 1 || got[0].Key != first[0].Key || !got[0].History || got[0].Standing || got[0].Ended || !strings.Contains(got[0].Body, "broker:3:") || !strings.Contains(got[0].PublicBody, "broker:3:") {
				t.Fatalf("pages = %+v, want it ended, naming the snapshot that read", got)
			}
			ended := got[0]
			s.fullSnapshot("joint", 4, unknownComponent)
			if redelivered {
				s.out[len(s.out)-1].ID = firstID
			}
			got = unreadRecordPages(t, s)
			if len(got) != 2 || got[0] != ended || got[1].History || !got[1].Standing || got[1].Key == ended.Key {
				t.Errorf("pages = %+v, want the first unchanged and a new one standing", got)
			}
		})
	}
}

// TestASnapshotThatMissesAValueStillEndsTheRun: it was read, so it pages for
// the value it misses and not as a record that does not read; and a record
// that does not read never ends that value's page.
func TestASnapshotThatMissesAValueStillEndsTheRun(t *testing.T) {
	s := newStream(t)
	s.fullSnapshot("joint", 0, unknownComponent)
	s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
	s.fullSnapshot("joint", 2, unknownComponent)
	if got := unreadRecordPages(t, s); len(got) != 2 || !got[0].History || got[1].History {
		t.Errorf("unread-record pages = %+v, want one ended and one standing", got)
	}
	if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
		t.Errorf("unreadable-value pages = %+v, want one standing", got)
	}
}

// TestASnapshotTheEngineRefusesForItsAccountOrTimeEndsNoPage: one that reads,
// but names another account or is no later than the last, leaves the page
// standing, as the engine took no reading from it. The run of unread records
// is over all the same, so the next is a new page, and a snapshot the account
// can use ends both (ADR 0019, "Alerting": fail toward telling a person).
func TestASnapshotTheEngineRefusesForItsAccountOrTimeEndsNoPage(t *testing.T) {
	for name, refused := range map[string]func(*stream){
		"another account": func(s *stream) { s.fullSnapshot("other", 5) },
		"the same time":   func(s *stream) { s.fullSnapshot("joint", 1) },
		"an earlier time": func(s *stream) { s.fullSnapshot("joint", 0) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.fullSnapshot("joint", 1)
			s.fullSnapshot("joint", 2, unknownComponent)
			refused(s)
			if got := unreadRecordPages(t, s); len(got) != 1 || got[0].History {
				t.Fatalf("pages = %+v, want one standing", got)
			}
			s.fullSnapshot("joint", 3, unknownComponent)
			if got := unreadRecordPages(t, s); len(got) != 2 || got[0].History || got[1].History || got[0].Key == got[1].Key {
				t.Fatalf("pages = %+v, want two standing", got)
			}
			s.fullSnapshot("joint", 4)
			if got := unreadRecordPages(t, s); len(got) != 2 || !got[0].History || !got[1].History {
				t.Errorf("pages = %+v, want both ended", got)
			}
		})
	}
}

// TestAnIRAIsPagedForARecordThatCannotBeRead: the page is every account's,
// and an IRA's says nothing of the margin account's sale or alarm (ADR 0026,
// point 6).
func TestAnIRAIsPagedForARecordThatCannotBeRead(t *testing.T) {
	s := newIRAStream(t)
	s.fullSnapshot(iraInstance, 60, unknownComponent)
	got := unreadRecordPages(t, s)
	if len(got) != 1 || got[0].Title != iraInstance+": broker snapshot record could not be read" {
		t.Fatalf("pages = %+v, want one", got)
	}
	for _, word := range []string{"98%", "margin", "boost", "excess"} {
		if strings.Contains(strings.ToLower(got[0].Body), word) {
			t.Errorf("the IRA's page says %q: %s", word, got[0].Body)
		}
	}
	s.fullSnapshot(iraInstance, 61)
	if got := unreadRecordPages(t, s); len(got) != 1 || !got[0].History {
		t.Errorf("pages = %+v, want it ended", got)
	}
}

// TestAnUnreadRecordPageIsNamedNeverHeld: no maintenance window holds it.
func TestAnUnreadRecordPageIsNamedNeverHeld(t *testing.T) {
	if !slices.Contains(report.NeverHeld, kindSnapshotRecordUnread) {
		t.Errorf("%s is not in NeverHeld", kindSnapshotRecordUnread)
	}
}
