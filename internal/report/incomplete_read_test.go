package report

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The adapter's episode record of an incomplete start-up or reconnect read
// (docs/manual/ibkr-adapter.md, "A reading of positions or cash that stays
// incomplete"; ADR 0019 and ADR 0025, amendments of 2026-12-14). Every
// record here is synthetic.

var readStart = time.Date(2026, time.March, 7, 15, 0, 0, 0, time.UTC)

func episodeRecord(started time.Time, startKnown bool, lastRead time.Time, deliveries, orderDue string) []byte {
	known := "true"
	if !startKnown {
		known = "false"
	}
	return []byte(`{"attempts": 3, "deliveries_waiting": [` + deliveries + `], "last_read": "` + lastRead.Format("2006-01-02T15:04:05.000000") + `Z", ` +
		`"order_due": "` + orderDue + `", "reason": "IBKR's account could not be read in full (cash unread)", ` +
		`"start_known": ` + known + `, "started": "` + started.Format("2006-01-02T15:04:05") + `Z", "version": 1}`)
}

func TestAnIncompleteReadPagesNothingBeforeSixtyMinutesWithNoDeliveryWaiting(t *testing.T) {
	raw := episodeRecord(readStart, true, readStart.Add(21*time.Minute), "", "")
	alerts, err := IncompleteReadAlerts("boost", raw, readStart.Add(59*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 0 {
		t.Fatalf("paged before 60 minutes: %+v", alerts)
	}
}

func TestAnIncompleteReadPagesOnceAtSixtyMinutesUnderOneKeyPerEpisode(t *testing.T) {
	first, err := IncompleteReadAlerts("boost", episodeRecord(readStart, true, readStart.Add(51*time.Minute), "", ""), readStart.Add(60*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 {
		t.Fatalf("want one page at 60 minutes, got %+v", first)
	}
	a := first[0]
	if a.Kind != KindIncompleteRead || a.Severity != Urgent || a.Repeat {
		t.Errorf("want one urgent, unrepeated page, got kind %q severity %q repeat %v", a.Kind, a.Severity, a.Repeat)
	}
	if a.Class(false) != CapitalSafety || a.Class(true) != CapitalSafety {
		t.Errorf("the 60-minute page must page at any hour (capital-safety), got %q", a.Class(false))
	}
	if !strings.HasPrefix(a.Key, IncompleteReadKeyPrefix("boost")) {
		t.Errorf("key %q does not begin with the instance's prefix %q", a.Key, IncompleteReadKeyPrefix("boost"))
	}
	if a.Title != "boost: waiting for a complete IBKR reading since 2026-03-07T15:00:00Z" {
		t.Errorf("title = %q", a.Title)
	}
	for _, want := range []string{"cash unread", "3 reads", "nothing is sent"} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("body lacks %q: %s", want, a.Body)
		}
	}
	// A later firing of the same episode, after more reads, is the same
	// incident: the reporter's de-dup by key keeps it to one page.
	later, err := IncompleteReadAlerts("boost", episodeRecord(readStart, true, readStart.Add(3*time.Hour), "", ""), readStart.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(later) != 1 || later[0].Key != a.Key {
		t.Fatalf("a later firing of the same episode must keep the key %q, got %+v", a.Key, later)
	}
	// Another episode, started later, is a new incident.
	next, err := IncompleteReadAlerts("boost", episodeRecord(readStart.Add(5*time.Hour), true, readStart.Add(6*time.Hour), "", ""), readStart.Add(7*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0].Key == a.Key {
		t.Fatalf("a new episode needs a key of its own, got %+v", next)
	}
}

func TestAnIncompleteReadWhoseStartIsUnknownPagesAtOnce(t *testing.T) {
	alerts, err := IncompleteReadAlerts("trad-ira", episodeRecord(readStart, false, readStart, "", ""), readStart.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || alerts[0].Kind != KindIncompleteRead {
		t.Fatalf("an unknown start may already be past 60 minutes, so it pages at once: %+v", alerts)
	}
	if !strings.Contains(alerts[0].Title, "an unknown time") {
		t.Errorf("title must not claim a start it does not know: %q", alerts[0].Title)
	}
}

func TestAWallClockBeforeTheLatestReadPagesAtOnce(t *testing.T) {
	// The clock stepped back: the record's own latest read is after now, so
	// the elapsed time cannot be trusted and the page fails toward sending
	// (ADR 0025, amended 2026-12-14, clarification 4).
	raw := episodeRecord(readStart, true, readStart.Add(50*time.Minute), "", "")
	alerts, err := IncompleteReadAlerts("boost", raw, readStart.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || alerts[0].Kind != KindIncompleteRead {
		t.Fatalf("want the page at once after a backward clock step, got %+v", alerts)
	}
}

func TestTheWaitingDeliveriesPageAtOnceAsOnePageNamingThem(t *testing.T) {
	// One page for the deliveries waiting, not one per input (ADR 0025,
	// amended 2026-12-14: "pages once ... and not on every try").
	var names []string
	for i := 0; i < 200; i++ {
		names = append(names, fmt.Sprintf(`"in-%03d"`, i))
	}
	raw := episodeRecord(readStart, true, readStart, strings.Join(names, ", ")+`, "in-000"`, "")
	alerts, err := IncompleteReadAlerts("boost", raw, readStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 {
		t.Fatalf("want one page for 200 waiting deliveries and no 60-minute page yet, got %d", len(alerts))
	}
	a := alerts[0]
	if a.Kind != KindIncompleteReadDelivery || a.Severity != Urgent || a.Repeat || a.Class(false) != CapitalSafety {
		t.Errorf("a waiting delivery is one urgent page at any hour: %+v", a)
	}
	if !strings.HasPrefix(a.Key, IncompleteReadKeyPrefix("boost")) {
		t.Errorf("key %q lacks the instance prefix", a.Key)
	}
	if a.Title != "boost: 200 deliveries wait for a complete IBKR reading" || !strings.Contains(a.Body, "in-000, in-001, in-002") {
		t.Errorf("the page names the count and the first deliveries: %q / %q", a.Title, a.Body)
	}
	// The same set pages under the same key; one more delivery waiting is a new page.
	again, _ := IncompleteReadAlerts("boost", raw, readStart.Add(2*time.Minute))
	grown, _ := IncompleteReadAlerts("boost", episodeRecord(readStart, true, readStart, strings.Join(names, ", ")+`, "in-new"`, ""), readStart.Add(3*time.Minute))
	if again[0].Key != a.Key || grown[0].Key == a.Key {
		t.Errorf("key must follow the set of waiting deliveries: %q %q %q", a.Key, again[0].Key, grown[0].Key)
	}
	// The 60-minute page is sent as well once it is due; neither cancels the other.
	both, err := IncompleteReadAlerts("boost", raw, readStart.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(both) != 2 {
		t.Fatalf("want the 60-minute page beside the delivery page, got %+v", both)
	}
}

func TestAWallClockBeforeTheStartPagesAtOnce(t *testing.T) {
	// Clarification 4: a step back never extends the 60 minutes beyond the start.
	raw := episodeRecord(readStart, true, readStart, "", "")
	alerts, err := IncompleteReadAlerts("boost", raw, readStart.Add(-30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || alerts[0].Kind != KindIncompleteRead {
		t.Fatalf("want the page at once when now is before the start, got %+v", alerts)
	}
}

func TestTheOrderDueReasonIsInThePage(t *testing.T) {
	raw := episodeRecord(readStart, true, readStart, `"in-1"`, "no open-order list of IBKR's has been completed")
	alerts, err := IncompleteReadAlerts("boost", raw, readStart.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0].Body, "no open-order list of IBKR's has been completed") {
		t.Fatalf("the page must say why an order is due: %+v", alerts)
	}
}

func TestAnEpisodeRecordOfAnyOtherShapeIsRefused(t *testing.T) {
	good := string(episodeRecord(readStart, true, readStart, `"in-1"`, ""))
	for name, raw := range map[string]string{
		"not JSON":               "{",
		"trailing text":          good + " x",
		"not an object":          "[]",
		"a key missing":          strings.Replace(good, `"order_due": "", `, "", 1),
		"an extra key":           strings.Replace(good, `"version": 1}`, `"version": 1, "paged": true}`, 1),
		"another version":        strings.Replace(good, `"version": 1}`, `"version": 2}`, 1),
		"a version as true":      strings.Replace(good, `"version": 1}`, `"version": true}`, 1),
		"a start without Z":      strings.Replace(good, `15:00:00Z"`, `15:00:00+00:00"`, 1),
		"a start not a time":     strings.Replace(good, `"started": "2026-03-07T15:00:00Z"`, `"started": "soonZ"`, 1),
		"a last read not a time": strings.Replace(good, `"last_read": "2026-03-07T15:00:00.000000Z"`, `"last_read": "soonZ"`, 1),
		"no attempts":            strings.Replace(good, `"attempts": 3`, `"attempts": 0`, 1),
		"attempts as text":       strings.Replace(good, `"attempts": 3`, `"attempts": "3"`, 1),
		"start_known not bool":   strings.Replace(good, `"start_known": true`, `"start_known": 1`, 1),
		"reason not text":        strings.Replace(good, `"reason": "IBKR's account could not be read in full (cash unread)"`, `"reason": 7`, 1),
		"deliveries not IDs":     strings.Replace(good, `["in-1"]`, `[1]`, 1),
		"deliveries not list":    strings.Replace(good, `["in-1"]`, `"in-1"`, 1),
		"a duplicated key":       strings.Replace(good, `"version": 1}`, `"version": 1, "version": 1}`, 1),
		"empty":                  "",
		"a value cut off":        `{"version": }`,
		"a null":                 strings.Replace(good, `"order_due": ""`, `"order_due": null`, 1),
		"deliveries null":        strings.Replace(good, `["in-1"]`, `null`, 1),
		"a delivery null":        strings.Replace(good, `["in-1"]`, `[null]`, 1),
		"a delivery empty":       strings.Replace(good, `["in-1"]`, `[""]`, 1),
		"read before start":      string(episodeRecord(readStart, true, readStart.Add(-time.Second), `"in-1"`, "")),
		"no closing brace":       strings.TrimSuffix(good, "}"),
		"closed by a bracket":    `{"reason": "IBKR"]`,
		"a key renamed":          strings.Replace(good, `"order_due"`, `"order_owed"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := IncompleteReadAlerts("boost", []byte(raw), readStart.Add(2*time.Hour)); err == nil {
				t.Fatalf("accepted %s", raw)
			}
		})
	}
}

func TestAnUnreadableEpisodeRecordIsSaidOnceAsOperational(t *testing.T) {
	a := IncompleteReadUnreadableAlert("boost", "permission denied", readStart)
	if a.Kind != KindIncompleteReadUnreadable || a.Repeat {
		t.Fatalf("want one notice, got %+v", a)
	}
	if a.Class(false) != Operational || a.Class(true) != Operational {
		t.Errorf("the notice is operational, got %q", a.Class(true))
	}
	if strings.HasPrefix(a.Key, IncompleteReadKeyPrefix("boost")) || !strings.HasPrefix(a.Key, IncompleteReadUnreadableKeyPrefix("boost")) {
		t.Errorf("the notice's key %q must have a prefix of its own, apart from the episode's pages", a.Key)
	}
	if a.Title != "boost: the reporter cannot read the adapter's incomplete-read record" || !strings.Contains(a.Body, "permission denied") {
		t.Errorf("title %q body %q", a.Title, a.Body)
	}
}

func TestTheDashboardsLineForAnOpenEpisode(t *testing.T) {
	known := episodeRecord(readStart, true, readStart.Add(21*time.Minute), "", "")
	for name, tc := range map[string]struct {
		raw  []byte
		want string
	}{
		"start known":   {known, "waiting for a complete IBKR reading since 2026-03-07 15:00Z (3 attempts, latest read 2026-03-07 15:21Z)"},
		"one attempt":   {[]byte(strings.Replace(string(known), `"attempts": 3`, `"attempts": 1`, 1)), "waiting for a complete IBKR reading since 2026-03-07 15:00Z (1 attempt, latest read 2026-03-07 15:21Z)"},
		"start unknown": {episodeRecord(readStart, false, readStart.Add(21*time.Minute), "", ""), "waiting for a complete IBKR reading since an unknown time (3 attempts, latest read 2026-03-07 15:21Z)"},
	} {
		got, err := IncompleteReadWaiting(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tc.want)
		}
	}
	if got, err := IncompleteReadWaiting(known[:40]); err == nil || got != "" {
		t.Errorf("part of a record gave %q, %v; want an error", got, err)
	}
	// A value of another kind is said in plain words, naming its key.
	for key, swap := range map[string][2]string{
		"start_known":        {`"start_known": true`, `"start_known": "yes"`},
		"last_read":          {`"last_read": "2026-03-07T15:21:00.000000Z"`, `"last_read": 5`},
		"deliveries_waiting": {`"deliveries_waiting": []`, `"deliveries_waiting": [7]`},
	} {
		_, err := IncompleteReadWaiting([]byte(strings.Replace(string(known), swap[0], swap[1], 1)))
		if want := "incomplete-read record: " + key + " is not the kind of value the adapter writes"; err == nil || err.Error() != want {
			t.Errorf("%s: got %v, want %q", key, err, want)
		}
	}
}

// TestACutOffReadingsPageSaysWhatTheAdapterDoes: a reading after the close,
// or a reconciliation owed, that IBKR keeps cutting off is taken again at
// once on a new link, so its page claims neither a kept link nor a read every
// 30 minutes, unless an incomplete reconnect read joined the episode (ADR
// 0025, clarification of 2026-12-15).
func TestACutOffReadingsPageSaysWhatTheAdapterDoes(t *testing.T) {
	const atOnce, backOff = "takes the reading again at once", "every 30 minutes"
	for _, c := range []struct {
		reason          string
		atOnce, backOff bool
	}{
		{"IBKR's account could not be read in full (cash unread)", false, true},
		{"the reading after the close at 2026-03-06T21:00:00Z was cut off: IBKR did not finish its positions", true, false},
		{"the reconciliation owed after the start or reconnect was cut off: IBKR did not finish its positions", true, false},
		{"the reading after the close at 2026-03-06T21:00:00Z was cut off: synthetic; since then, at a start or reconnect: cash unread", true, true},
	} {
		raw := strings.Replace(string(episodeRecord(readStart, true, readStart.Add(51*time.Minute), `"stream file synthetic"`, "")),
			"IBKR's account could not be read in full (cash unread)", c.reason, 1)
		alerts, err := IncompleteReadAlerts("boost", []byte(raw), readStart.Add(time.Hour))
		if err != nil || len(alerts) != 2 {
			t.Fatalf("%q: alerts = %+v, err = %v, want both pages", c.reason, alerts, err)
		}
		for _, a := range alerts {
			if strings.Contains(a.Body, atOnce) != c.atOnce || strings.Contains(a.Body, backOff) != c.backOff || strings.Contains(a.Body, "keeps its link") == c.atOnce {
				t.Errorf("%q: wrong account of what the adapter does: %s", c.reason, a.Body)
			}
		}
		if do := WhatToDo(alerts[0].Title); strings.Contains(do, backOff) {
			t.Errorf("the short page promises a read %s whatever the case: %s", backOff, do)
		}
	}
}
