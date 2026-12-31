package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// carriedIncidentReconciliation is the journal of a fresh run whose approval,
// written before approvals recorded orders (a schema version before
// event.OperatorRunApprovedOrderScopeVersion), carried a Degraded incident in
// force whose orders it does not record (event.IncidentInForce), followed by a morning reconciliation that finds
// the instrument and the cash short: the longest Degraded page the account's
// state can produce, since its effect names instruments, cash and the
// incident's unknown orders, and ends with the note on those orders.
func carriedIncidentReconciliation(t *testing.T, cfg event.Envelope, account, instrument string) []event.Envelope {
	t.Helper()
	at := t0.Add(24 * time.Hour)
	approved := event.OperatorRunApprovedPayload{
		AccountID: account, PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: t0, Boost: event.BoostStateInForce{Latched: new(false)},
		IncidentInForce: &event.IncidentInForce{
			IncidentID: "engine-state:" + account + ":0", State: event.EngineStateDegraded,
			ScopeInstrumentIDs: []string{instrument}, ScopeCashComponents: []string{event.ReconciliationComponentCash}, SaleAttempted: new(true),
		},
	}
	input := event.ReconciliationPayload{
		AccountID: account, ReconciliationID: "morning:r", Trigger: event.ReconciliationTriggerMorning, AsOf: at,
		Unreadable: []string{}, Positions: []event.AccountPosition{{InstrumentID: instrument, Quantity: 140}}, TotalCash: -4712.3, Currency: "USD",
	}
	result := event.ReconciliationResultPayload{
		AccountID: account, ReconciliationID: "morning:r", InputID: "r", AnchorID: "snapshot:0",
		Classification: event.ReconciliationUnexplained, Action: event.ReconciliationActionDegrade, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentCash, Book: -470000, Expected: -470000, Observed: -471230, Residual: -1230, Explanations: []string{}},
			{Component: event.ReconciliationComponentPosition, InstrumentID: instrument, Book: 147, Expected: 147, Observed: 140, Residual: -7, Explanations: []string{}},
		},
		ScopeInstrumentIDs: []string{instrument}, ScopeCashComponents: []string{event.ReconciliationComponentCash},
		Detail: "unexplained: total cash: expected -4700.00 USD, broker -4712.30 (residual -12.30); " + instrument + ": book 147, expected 147, broker 140 (residual -7)",
	}
	_, strategy, err := report.AccountOf([]event.Envelope{cfg})
	if err != nil {
		t.Fatal(err)
	}
	if strategy == event.TargetWeightStrategyMomentum {
		// An IRA makes no sale back to 98% (ADR 0026, point 4).
		approved.Boost, approved.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{}
		approved.IncidentInForce.SaleAttempted = new(false)
	}
	log := []event.Envelope{cfg, envelope(t, 2, event.OperatorRunApprovedEventType, event.OperatorRunApprovedOrderScopeVersion-1, "operator-run-approved:x", t0, approved)}
	if strategy == event.TargetWeightStrategyMomentum {
		// A momentum run records that it accepted the approval, the only
		// evidence it did (ADR 0027, note of 2026-10-28).
		accepted := envelope(t, uint64(len(log)+1), event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, "approval-accepted:x", t0, event.RunApprovalAcceptedPayload{
			AccountID: account, ApprovalID: "operator-run-approved:x", ApprovalSequence: 2,
		})
		// The recorder stamps the acceptance with the approval it decided on
		// (docs/manual/restart.md, "The IRA records which approval it accepted").
		accepted.CausationID = "operator-run-approved:x"
		log = append(log, accepted)
	}
	res := envelope(t, uint64(len(log)+2), event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:"+account+":r", at, result)
	res.CausationID = "r"
	return append(log, envelope(t, uint64(len(log)+1), event.ReconciliationEventType, event.ReconciliationSchemaVersion, "r", at, input), res)
}

// TestTheUnknownOrdersPageLeadsPushoverWithWhatToDo: Pushover cuts a message
// at 1024 characters, and the Degraded page of a carried incident whose
// orders are unknown (an approval recorded before approvals stated orders,
// schema version 6 or earlier) is longer than that on both accounts. So Pushover gets
// the short page (docs/manual/alerts-and-dashboard.md, "Pushover details"): the title, what to do now whole, where the full text
// is, and the alert key, while ntfy and the alerts repository keep the full
// text.
func TestTheUnknownOrdersPageLeadsPushoverWithWhatToDo(t *testing.T) {
	for _, c := range []struct {
		name, instance, account, instrument string
		cfg                                 event.Envelope
	}{
		{"joint", "boost", "joint", "SPY", haltedEntries(t)[0].Envelope},
		{"ira", "trad-ira", "trad-ira", "AAA", iraEntries(t, "trad-ira")[0].Envelope},
	} {
		alerts, err := report.Alerts(carriedIncidentReconciliation(t, c.cfg, c.account, c.instrument), c.instance)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var page *report.Alert
		for i := range alerts {
			if alerts[i].Kind == report.KindReconciliation {
				page = &alerts[i]
			}
		}
		if page == nil {
			t.Fatalf("%s: no reconciliation page among %d alerts", c.name, len(alerts))
		}
		if n := len([]rune(page.Body)); n <= pushoverMessageLimit {
			t.Fatalf("%s: the body is %d characters; this case is the page too long for Pushover", c.name, n)
		}
		msg := pushoverMessage(*page)
		if n := len([]rune(msg)); n > pushoverMessageLimit {
			t.Errorf("%s: the message is %d characters, over Pushover's %d", c.name, n, pushoverMessageLimit)
		}
		do := report.WhatToDo(page.Title)
		want := page.Title + "\n\n" + do + "\n\n" + pushoverFullTextLine(*page) + "\n\nAlert: " + page.Key + " (" + page.AccountID + ")"
		if do == "" || msg != want {
			t.Errorf("%s: Pushover's page is\n%s\nwant\n%s", c.name, msg, want)
		}
	}
}

// pageTitleExtras are the alert titles cmd/reporter sets itself, beside
// internal/report's, that reach Pushover.
var pageTitleExtras = []string{
	"%s: the daily summary has no channel: name your own ntfy server",
	"%s: %s session used by another login",
	"%s: IB Gateway is logged in but IBKR's servers are unreachable",
}

// TestEveryAlertsPushoverPageKeepsItsWhatToDoWhole: for every alert title
// the reporter sends, of every kind, a Pushover page with the longest body,
// title, key and account the channel can be handed still fits Pushover's
// limit and keeps the alert's what-to-do sentence whole, ahead of where the
// full text is and the alert key. The sentences are held to the manual by
// internal/manualaudit.
func TestEveryAlertsPushoverPageKeepsItsWhatToDoWhole(t *testing.T) {
	formats := report.WhatToDoTitles()
	if len(formats) < 30 {
		t.Fatalf("WhatToDo knows %d alert titles; every alert title needs one", len(formats))
	}
	for _, extra := range pageTitleExtras {
		if !slices.Contains(formats, extra) {
			t.Errorf("WhatToDo does not know the reporter's own title %q", extra)
		}
	}
	verb := regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z%]`)
	for _, format := range formats {
		for _, fill := range []string{"trad-ira", strings.Repeat("é", 300)} {
			title := verb.ReplaceAllStringFunc(format, func(v string) string {
				if v == "%%" {
					return "%"
				}
				return fill
			})
			do := report.WhatToDo(title)
			if do == "" {
				t.Errorf("%q: no what-to-do sentence", format)
				continue
			}
			for _, a := range []report.Alert{
				{Key: "synthetic:" + fill, AccountID: "trad-ira", Title: title, Body: strings.Repeat("b", 5000)},
				{Key: strings.Repeat("k", 5000), AccountID: strings.Repeat("a", 5000), Title: title, Body: strings.Repeat("b", 5000)},
			} {
				msg := pushoverMessage(a)
				if n := len([]rune(msg)); n > pushoverMessageLimit {
					t.Errorf("%q: the message is %d characters, over Pushover's %d", format, n, pushoverMessageLimit)
				}
				i := strings.Index(msg, "\n\n"+do+"\n\n"+pushoverFullTextLine(a)+"\n\nAlert: ")
				if i < 0 {
					t.Errorf("%q: the page does not keep %q whole before the full-text line and the key:\n%s", format, do, msg)
					continue
				}
				if !strings.HasPrefix(title, strings.TrimSuffix(msg[:i], "\u2026")) {
					t.Errorf("%q: the page does not open with the title: %q", format, msg[:i])
				}
				if strings.Contains(msg, "bbb") {
					t.Errorf("%q: the page carries the body; Pushover gets the short page", format)
				}
			}
		}
	}
}

// TestThePagesFullTextLineNamesOnlyWhereTheTextIs: the dashboard lists only
// alerts read from the journal (docs/manual/alerts-and-dashboard.md,
// "The dashboard"), so the page names it only for those; a page the reporter
// raises from the host, such as a failed unit or a logged-out Gateway, never
// sends the owner to it.
func TestThePagesFullTextLineNamesOnlyWhereTheTextIs(t *testing.T) {
	for _, c := range []struct {
		kind      report.Kind
		dashboard bool
	}{
		{report.KindReconciliation, true},
		{report.KindSaleByHand, true},
		{"snapshot-unreadable", true},
		{"snapshot-record-unread", true},
		{"close-reading-failed", true},
		{"history-blocked", true},
		{report.KindUnitFailed, false},
		{report.KindGatewayLoggedOut, false},
		{report.KindStateAtStart, false},
		{report.KindChannelRefused, false},
		// The dashboard lists unacknowledged orders and unread reports too,
		// but these pages name only the reporter's channels (journalKinds).
		{report.KindUnacknowledged, false},
		{report.KindAcknowledged, false},
		{report.KindRetired, false},
		{report.KindVenueReportUnread, false},
		{"synthetic", false},
	} {
		msg := pushoverMessage(report.Alert{Key: "k", Kind: c.kind, Title: "joint: synthetic", Body: "b"})
		if got := strings.Contains(msg, "and the dashboard"); got != c.dashboard {
			t.Errorf("%s: names the dashboard %v, want %v:\n%s", c.kind, got, c.dashboard, msg)
		}
		if !strings.Contains(msg, pushoverFullTextLine(report.Alert{Kind: c.kind})) {
			t.Errorf("%s: no full-text line", c.kind)
		}
	}
	// A page superseded before its first delivery is still sent, but the
	// dashboard lists it no more (report.Alert.History), so the page does not
	// send the owner there.
	msg := pushoverMessage(report.Alert{Key: "k", Kind: report.KindSellEnded, Title: "joint: synthetic", Body: "b", History: true})
	if strings.Contains(msg, "and the dashboard") {
		t.Errorf("a history page names the dashboard, which no longer lists it:\n%s", msg)
	}
}

// TestAnInstanceGatewaysPageKeepsItsInstruction: present() names a separate
// Gateway "IB Gateway (<instance>)" in its titles (server.md, "The
// Traditional IRA's Gateway"); each of those pages still leads with its own
// instruction, naming that instance's unit, never the index fallback.
func TestAnInstanceGatewaysPageKeepsItsInstruction(t *testing.T) {
	fallback := report.WhatToDo("synthetic: a title no table knows")
	g := gatewayTarget{instance: "trad-ira"}
	for _, title := range []string{
		"host: IB Gateway is logged out",
		"host: IB Gateway reset wait",
		"host: IB Gateway is logged in but IBKR's servers are unreachable",
	} {
		a := g.present(report.Alert{Key: "k", AccountID: "host", Title: title})
		if !strings.Contains(a.Title, "IB Gateway (trad-ira)") {
			t.Fatalf("present did not name the instance: %q", a.Title)
		}
		do := report.WhatToDo(a.Title)
		if do == fallback || (strings.Contains(do, "ti-gateway") && !strings.Contains(do, "trad-ira")) {
			t.Errorf("%q: %q", a.Title, do)
		}
		if !strings.Contains(pushoverMessage(a), do) {
			t.Errorf("%q: the page does not carry %q", a.Title, do)
		}
	}
}

// TestAPagesKeyThatFitsIsKeptWhole: the title is cut first and the key and
// account only past it (alerts-and-dashboard.md, "Pushover details"), so a
// key that fits beside a short title is never cut.
func TestAPagesKeyThatFitsIsKeptWhole(t *testing.T) {
	title := "joint: the history of earlier runs is unavailable"
	middle := "\n\n" + report.WhatToDo(title) + "\n\n" + pushoverFullTextLine(report.Alert{Kind: report.KindHistoryUnavailable}) + "\n\n"
	keyRoom := pushoverMessageLimit - utf8.RuneCountInString(middle) - utf8.RuneCountInString(title) - len("Alert: ")
	if keyRoom <= 0 || keyRoom > pushoverKeyLimit {
		t.Fatalf("no key fits beside the title in this case (room %d)", keyRoom)
	}
	key := strings.Repeat("k", keyRoom)
	msg := pushoverMessage(report.Alert{Key: key, Kind: report.KindHistoryUnavailable, Title: title})
	if !strings.HasSuffix(msg, "Alert: "+key) || !strings.HasPrefix(msg, title+"\n\n") {
		t.Errorf("a key and title that fit are cut:\n%s", msg)
	}
	if n := utf8.RuneCountInString(msg); n > pushoverMessageLimit {
		t.Errorf("page is %d characters", n)
	}
}

// TestEverySaleToMakeByHandKeepsItsAlertKeyWhole: the longest phone lines,
// those of the refused and withheld sales with or without a blocked history,
// leave room on the page for the title and the whole key, which the owner
// needs for operator acknowledge (docs/manual/alerts-and-dashboard.md,
// "Pushover details"). The keys are the longest the code forms: a withheld
// sale's event ID is "sale-withheld:" with the client order ID ("tw-" and 24
// hex digits) and the triggering input's ID, whose longest form is the IBKR
// adapter's in-session broker snapshot: its source, the event type, 32 hex
// digits and the ":urgent-snapshot" suffix (adapter/ibkr/urgent_snapshot.py).
// The account is the longest the engines run ("trad-ira", deploy/etc/engines)
// and the instrument a five-letter ticker; the not-positive key and the
// refused key are given a generous tag. Each page keeps keyMargin characters
// spare, so a word added to a phone line fails here before it cuts a key.
func TestEverySaleToMakeByHandKeepsItsAlertKeyWhole(t *testing.T) {
	const account = "trad-ira"
	const keyMargin = 10
	clientID := "tw-" + strings.Repeat("a", 24)
	input := "ibkr:" + event.BrokerSnapshotEventType + ":" + strings.Repeat("b", 32) + ":urgent-snapshot"
	withheld := "sale-by-hand:sale-withheld:" + clientID + ":" + input + "@" + account
	instrument := strings.Repeat("I", 5)
	keys := map[string]string{
		"broker-values-unreadable":   withheld,
		"unknown-working-sell":       withheld,
		"non-positive-broker-values": "sale-by-hand:non-positive-broker-values:" + strings.Repeat("t", 64) + ":" + instrument + "@" + account,
	}
	var pages []report.Alert
	for reason, key := range keys {
		hand := "sell by hand"
		if reason == "unknown-working-sell" {
			hand = "check IBKR before any sale"
		}
		for _, how := range []string{hand, "check IBKR by orderRef first"} {
			pages = append(pages, report.Alert{Key: key, Kind: report.KindSaleByHand, AccountID: account,
				Title: account + ": sale of " + instrument + " withheld, " + how + " (" + reason + ")", Body: strings.Repeat("b", 5000)})
		}
	}
	for _, how := range []string{"sell by hand", "check IBKR by orderRef first"} {
		pages = append(pages, report.Alert{Key: "sale-refused:" + clientID + "@" + account, Kind: report.KindSaleByHand, AccountID: account,
			Title: account + ": sale back to 98% refused, " + how + " (" + instrument + ")", Body: strings.Repeat("b", 5000)})
	}
	for _, a := range pages {
		if strings.HasPrefix(report.WhatToDoAbout(a), "Find this alert's title") {
			t.Fatalf("%q takes no format", a.Title)
		}
		msg := pushoverMessage(a)
		if want := "\n\nAlert: " + a.Key + " (" + account + ")"; !strings.HasSuffix(msg, want) {
			t.Errorf("%s: the key is cut (%d characters, line %d):\n%s", a.Title, utf8.RuneCountInString(msg), utf8.RuneCountInString(report.WhatToDoAbout(a)), msg)
		}
		if spare := pushoverMessageLimit - utf8.RuneCountInString(msg); spare < keyMargin {
			t.Errorf("%s: %d characters spare on the page, want at least %d (line %d)", a.Title, spare, keyMargin, utf8.RuneCountInString(report.WhatToDoAbout(a)))
		}
	}
}

// TestTheHistoryUnavailablePageKeepsItsTitleAndKeyWhole: the
// history-unavailable line opens with the every-alert opener, and the page
// still keeps its title, its whole what-to-do line and its whole key, which
// the owner needs for operator acknowledge, for every cause of a broken chain
// and the repeated-key marker (docs/manual/alerts-and-dashboard.md, "Pushover
// details"). The account is the longest the engines run ("trad-ira",
// deploy/etc/engines) and both log names are 24 characters; the key stays
// whole up to 31, the limit the manual states. Each page keeps keyMargin
// characters spare, so a word added to the line, or a longer cause, fails
// here before it cuts a key.
func TestTheHistoryUnavailablePageKeepsItsTitleAndKeyWhole(t *testing.T) {
	const account = "trad-ira"
	const keyMargin = 10
	run, previous := "run-"+strings.Repeat("r", 16)+".log", "run-"+strings.Repeat("p", 16)+".log"
	if len(run) != 24 || len(previous) != 24 {
		t.Fatalf("the log names are %d and %d characters, want 24", len(run), len(previous))
	}
	marked := false
	for _, cause := range []string{restart.CauseUnreadable, restart.CauseHashMismatch, restart.CauseIdentity, restart.CauseUnapproved, restart.CauseApproval, restart.CauseLoop} {
		reasons := []string{"a synthetic reason"}
		if cause == restart.CauseUnreadable {
			reasons = append(reasons, restart.RepeatedKeyReason+" (line 2, at envelope.id)", restart.ReconciliationInputReason+" (result:run1)")
		}
		for _, reason := range reasons {
			broken := &restart.ChainError{Run: run, Previous: previous, Cause: cause, Reason: reason}
			a := report.HistoryUnavailableAlert(account, report.History{Broken: broken}, time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC))
			marked = marked || restart.RepeatsKey(broken) && strings.HasSuffix(a.Key, ":repeats-key")
			do := report.WhatToDoAbout(a)
			if !strings.HasPrefix(do, "Read this alert and every other alert first") {
				t.Fatalf("%s: the line does not open with the every-alert opener: %q", a.Key, do)
			}
			msg := pushoverMessage(a)
			if !strings.HasPrefix(msg, a.Title+"\n\n") {
				t.Errorf("%s: the title is cut:\n%s", a.Key, msg)
			}
			if !strings.Contains(msg, "\n\n"+do+"\n\n") {
				t.Errorf("%s: the what-to-do line is cut:\n%s", a.Key, msg)
			}
			if want := "\n\nAlert: " + a.Key + " (" + account + ")"; !strings.HasSuffix(msg, want) {
				t.Errorf("%s: the key is cut (%d characters, line %d):\n%s", a.Key, utf8.RuneCountInString(msg), utf8.RuneCountInString(do), msg)
			}
			if spare := pushoverMessageLimit - utf8.RuneCountInString(msg); spare < keyMargin {
				t.Errorf("%s: %d characters spare on the page, want at least %d (line %d)", a.Key, spare, keyMargin, utf8.RuneCountInString(do))
			}
		}
	}
	if !marked {
		t.Error("no page carried the repeated-key marker, so its longest key went unchecked")
	}
}

// TestAReconciliationInputHistoryPageSaysLeaveItNeverRestore: the phone's
// line for a break at an earlier log refused for a reconciliation result
// recorded as an input gives only the evidence-preservation stop, never the
// restore advice, as its full text does (AGENTS.md rule 6;
// alerts-and-dashboard.md, "The history across restarts").
func TestAReconciliationInputHistoryPageSaysLeaveItNeverRestore(t *testing.T) {
	broken := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: restart.ReconciliationInputReason + " (result:run1)"}
	msg := pushoverMessage(report.HistoryUnavailableAlert("joint", report.History{Broken: broken}, time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)))
	for _, w := range []string{"leave it exactly as it is and stop for a person", "never restore over it"} {
		if !strings.Contains(msg, w) {
			t.Errorf("the page lacks %q:\n%s", w, msg)
		}
	}
	for _, never := range []string{"otherwise restore", "from a backup", "rsync", "cp -p"} {
		if strings.Contains(msg, never) {
			t.Errorf("the page says %q:\n%s", never, msg)
		}
	}
}
