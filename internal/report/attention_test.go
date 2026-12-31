package report_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// declaredKinds are the values of every Kind constant the package declares,
// read from its source, so a kind added later is tested without being listed.
func declaredKinds(t *testing.T) []report.Kind {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []report.Kind
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if id, ok := spec.Type.(*ast.Ident); !ok || id.Name != "Kind" {
				return true
			}
			for _, v := range spec.Values {
				if lit, ok := v.(*ast.BasicLit); ok {
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					out = append(out, report.Kind(s))
				}
			}
			return true
		})
	}
	if len(out) < 35 {
		t.Fatalf("only %d kinds found: %v", len(out), out)
	}
	return out
}

// TestEveryKindNeedsActionUnlessItIsListedForInformation: the alerts for
// information are exactly the ones named here; every other kind, and one this
// build does not know, needs action (alerts-and-dashboard.md, "Action needed
// or for information").
func TestEveryKindNeedsActionUnlessItIsListedForInformation(t *testing.T) {
	information := map[report.Kind]bool{report.KindAcknowledged: true, report.KindAccountChanged: true}
	for _, k := range append(declaredKinds(t), "a kind no build knows", "") {
		want := report.ActionNeeded
		if information[k] {
			want = report.ForInformation
		}
		if got := (report.Alert{Kind: k}).Attention(); got != want {
			t.Errorf("%q is %q, want %q", k, got, want)
		}
		// The condition's mark is read for a reconciliation alone.
		if k != report.KindReconciliation {
			if got := (report.Alert{Kind: k, NoAction: true}).Attention(); got != want {
				t.Errorf("%q marked as needing no action is %q, want %q", k, got, want)
			}
		}
	}
}

// pendingAlerts are the pending-cash-read alerts of s.
func pendingAlerts(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	var out []report.Alert
	for _, a := range got {
		if strings.Contains(a.Title, "pending-cash-read") {
			out = append(out, a)
		}
	}
	return out
}

// TestAPendingCashReadIsForInformationOnlyWhileNothingIsWithheld: the same
// title is for information or needs action by what the account does: only an
// increase on a Normal account, with the kill switch off, withholds and stops
// nothing (ADR 0019, amended 2026-10-21).
func TestAPendingCashReadIsForInformationOnlyWhileNothingIsWithheld(t *testing.T) {
	kill := func(s *stream, n int, account string, engaged bool) {
		s.add(event.KillSwitchEventType, event.KillSwitchSchemaVersion, "kill:"+strconv.Itoa(n), day(n),
			event.KillSwitchPayload{AccountID: account, AsOf: day(n), Engaged: engaged, Operator: "owner", Detail: "by hand"})
	}
	for name, c := range map[string]struct {
		before   func(*stream)
		residual int64
		want     report.Attention
	}{
		"an increase, Normal": {func(*stream) {}, 50000, report.ForInformation},
		"a decrease, Normal":  {func(*stream) {}, -50000, report.ActionNeeded},
		"an increase, Degraded": {func(s *stream) {
			s.engineState(0, event.EngineStateDegraded, event.EngineStateReasonRiskLimitBreached, "TLT")
		}, 50000, report.ActionNeeded},
		"an increase, Halted": {func(s *stream) {
			s.engineState(0, event.EngineStateHalted, event.EngineStateReasonReconciliationUnverifiable)
		}, 50000, report.ActionNeeded},
		"an increase, kill switch engaged":   {func(s *stream) { kill(s, 0, "joint", true) }, 50000, report.ActionNeeded},
		"an increase, kill switch released":  {func(s *stream) { kill(s, 0, "joint", true); kill(s, 1, "joint", false) }, 50000, report.ForInformation},
		"an increase, another's kill switch": {func(s *stream) { kill(s, 0, "other", true) }, 50000, report.ForInformation},
		"an increase, release backdated before the engagement": {func(s *stream) {
			kill(s, 1, "joint", true)
			kill(s, 0, "joint", false)
		}, 50000, report.ActionNeeded},
		"an increase, release at the engagement's own time": {func(s *stream) {
			kill(s, 1, "joint", true)
			kill(s, 1, "joint", false)
		}, 50000, report.ForInformation},
		"an increase, kill switch unreadable": {func(s *stream) {
			kill(s, 0, "joint", false)
			s.out[len(s.out)-1].SchemaVersion = 99
		}, 50000, report.ActionNeeded},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			c.before(s)
			s.pendingRead(2, "reconciliation:1", c.residual, "")
			got := pendingAlerts(t, s)
			if len(got) != 1 {
				t.Fatalf("alerts = %+v", got)
			}
			a := got[0]
			info := c.want == report.ForInformation
			if a.Attention() != c.want || a.Repeat == info || a.Severity != report.Urgent {
				t.Errorf("attention %q, repeat %v, severity %q; want %q", a.Attention(), a.Repeat, a.Severity, c.want)
			}
			for _, body := range []string{a.Body, a.PublicBody} {
				if strings.Contains(body, "repeats until you acknowledge it") == info || strings.Contains(body, "sent once") != info || !strings.HasSuffix(body, a.Key) {
					t.Errorf("the text does not say how it is sent:\n%s", body)
				}
			}
		})
	}
}

// TestAnIncreaseWhileADecreasePendsNeedsAction: every buy stays withheld
// while any pending decrease is undecided, so an increase found then needs
// action and does not say buys continue; once the decrease is explained, one
// is for information again (ADR 0019, amended 2026-10-21, point 3).
func TestAnIncreaseWhileADecreasePendsNeedsAction(t *testing.T) {
	s := newStream(t)
	s.pendingRead(1, "reconciliation:1", -50000, "")
	s.pendingRead(2, "reconciliation:2", 80000, "")
	s.settled(3, "reconciliation:1", true)
	s.pendingRead(4, "reconciliation:3", 90000, "")
	got := pendingAlerts(t, s)
	if len(got) != 3 {
		t.Fatalf("alerts = %+v", got)
	}
	a := got[1]
	if a.Attention() != report.ActionNeeded || !a.Repeat {
		t.Errorf("attention %q, repeat %v, want an alert that needs action and repeats", a.Attention(), a.Repeat)
	}
	for _, body := range []string{a.Body, a.PublicBody} {
		if strings.Contains(body, "buys continue") || !strings.Contains(body, "buys are withheld while an earlier cash decrease is undecided, and sells and exits continue") {
			t.Errorf("the text does not say buys are withheld:\n%s", body)
		}
	}
	if got[2].Attention() != report.ForInformation || !strings.Contains(got[2].Body, "buys continue") {
		t.Errorf("after the decrease is explained: %+v", got[2])
	}
}

// settled records the decision of the pending read that input found.
func (s *stream) settled(n int, input string, explained bool) {
	p := event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "close:" + input, InputID: input, AnchorID: "snapshot:0",
		Classification: event.ReconciliationExplained, Action: event.ReconciliationActionContinue, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 150000, Observed: 150000, Explanations: []string{"cash-movement:1"}, Explained: true}},
		Detail:     "explained: the cash difference the reader has since recorded",
	}
	if !explained {
		p.Classification, p.Action = event.ReconciliationUnexplained, event.ReconciliationActionDegrade
		p.Components = []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 150000, Residual: 50000, Explanations: []string{}}}
		p.ScopeCashComponents = []string{event.ReconciliationComponentCash}
		p.Detail = "unexplained: total cash: the difference found pending a reading is not explained"
	}
	s.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "decision:"+input, day(n), p)
	s.caused("later:" + input)
}

// reconciliationLine is a reconciliation that needs action's phone line: the
// every-alert opener, then the recovery runbook (alerts-and-dashboard.md,
// "Pushover details").
const reconciliationLine = "Read this alert and every other alert first: if any says approval from this history is blocked or \"check IBKR by orderRef first\", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise follow docs/runbooks/reconciliation.md, \"First, in every case\"."

// TestWhatToDoAboutAReconciliationGoesByWhetherItNeedsAction: an increase and
// a decrease found pending share one title, and only the increase, which is
// for information, is spared the recovery runbook (alerts-and-dashboard.md,
// "Action needed or for information").
func TestWhatToDoAboutAReconciliationGoesByWhetherItNeedsAction(t *testing.T) {
	const runbook = reconciliationLine
	for _, c := range []struct {
		name      string
		change    int64
		attention report.Attention
		want      string
	}{
		{"for information", 50000, report.ForInformation, "Nothing now, if you moved money that day; otherwise check IBKR's activity for the transfer (docs/manual/reconciliation.md, \"A deposit or withdrawal you make\")."},
		{"action needed", -50000, report.ActionNeeded, runbook},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStream(t)
			s.pendingRead(1, "reconciliation:1", c.change, "")
			alerts := pendingAlerts(t, s)
			if len(alerts) != 1 || alerts[0].Attention() != c.attention {
				t.Fatalf("alerts = %+v, want one that is %q", alerts, c.attention)
			}
			if got := report.WhatToDo(alerts[0].Title); got != runbook {
				t.Fatalf("WhatToDo(%q) = %q, want %q", alerts[0].Title, got, runbook)
			}
			if got := report.WhatToDoAbout(alerts[0]); got != c.want {
				t.Errorf("WhatToDoAbout = %q, want %q", got, c.want)
			}
		})
	}
}

// TestWhatToDoAboutAnyOtherKindIsWhatItsTitleSays: the money-movement text is
// a reconciliation's alone, so another kind keeps its title's instruction
// whether it is for information or needs action.
func TestWhatToDoAboutAnyOtherKindIsWhatItsTitleSays(t *testing.T) {
	for _, k := range declaredKinds(t) {
		if k == report.KindReconciliation {
			continue
		}
		// The title is a reconciliation's, so the kind alone decides.
		a := report.Alert{Kind: k, NoAction: true, Title: "joint: reconciliation pending-cash-read (close:reconciliation:1)"}
		if got, want := report.WhatToDoAbout(a), reconciliationLine; got != want || got != report.WhatToDo(a.Title) {
			t.Errorf("%q: WhatToDoAbout = %q, want %q", k, got, want)
		}
	}
}

// TestWhatToDoAboutAReconciliationInputBreakSaysLeaveItNeverRestore: a break
// at an earlier log refused for a reconciliation result recorded as an input
// gets, after the every-alert opener, only the stop that leaves that log
// exactly as it is, never its title's restore advice (AGENTS.md rule 6;
// alerts-and-dashboard.md, "The history across restarts").
func TestWhatToDoAboutAReconciliationInputBreakSaysLeaveItNeverRestore(t *testing.T) {
	broken := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: restart.ReconciliationInputReason + " (result:run1)"}
	a := report.HistoryUnavailableAlert("joint", report.History{Broken: broken}, time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC))
	opener, _, ok := strings.Cut(reconciliationLine, "; otherwise ")
	if !ok {
		t.Fatalf("reconciliationLine %q has no every-alert opener", reconciliationLine)
	}
	want := opener + "; otherwise the engine wrote the earlier log that way, so no backup mends it: leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (alerts and dashboard, \"The history across restarts\")."
	got := report.WhatToDoAbout(a)
	if got != want {
		t.Errorf("WhatToDoAbout = %q, want %q", got, want)
	}
	if got == report.WhatToDo(a.Title) {
		t.Errorf("WhatToDoAbout is the title's instruction %q", got)
	}
	for _, never := range []string{"otherwise restore", "from a backup", "rsync", "cp -p"} {
		if strings.Contains(got, never) {
			t.Errorf("WhatToDoAbout says %q: %q", never, got)
		}
	}
}

// TestAnAlertForInformationIsOpenUntilItClears: it is listed in the daily
// summary while the difference pends, whether or not it was acknowledged, and
// is over once the difference is decided, either way; the decision that
// degrades is an alert of its own, which needs action and repeats.
func TestAnAlertForInformationIsOpenUntilItClears(t *testing.T) {
	s := newStream(t)
	s.pendingRead(1, "reconciliation:1", 50000, "")
	s.pendingRead(2, "reconciliation:2", 50000, "close:reconciliation:1")
	info := pendingAlerts(t, s)
	if len(info) != 1 || info[0].Ended {
		t.Fatalf("alerts = %+v", info)
	}
	want := "Open for information (each was sent once):\n  joint: reconciliation pending-cash-read (close:reconciliation:1), since " + day(1).UTC().Format("2006-01-02 15:04Z") + "\n"
	if got := report.OpenInformation(info); got != want {
		t.Errorf("OpenInformation = %q, want %q", got, want)
	}
	s.ack("ack", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: info[0].Key, AcknowledgedBy: "owner", AcknowledgedAt: day(2)})
	if got := report.OpenInformation(pendingAlerts(t, s)); got != want {
		t.Errorf("acknowledged, OpenInformation = %q, want %q", got, want)
	}
	for _, explained := range []bool{true, false} {
		end := newStream(t)
		end.pendingRead(1, "reconciliation:1", 50000, "")
		end.ack("ack", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: info[0].Key, AcknowledgedBy: "owner", AcknowledgedAt: day(2)})
		end.settled(4, "reconciliation:1", explained)
		got, err := report.Alerts(end.out, "boost")
		if err != nil || !got[0].Ended || !got[0].History || report.OpenInformation(got) != "" {
			t.Fatalf("explained %v: %+v, %v", explained, got, err)
		}
		if explained {
			if len(got) != 1 {
				t.Errorf("an explained difference sends nothing more: %+v", got)
			}
			continue
		}
		if len(got) != 2 || got[1].Key == got[0].Key || !got[1].Repeat || got[1].Acknowledged || got[1].Attention() != report.ActionNeeded {
			t.Errorf("the turn to Degraded is not a new alert that needs action: %+v", got)
		}
	}
	// Momentary notices, and alerts that need action, are never listed.
	if got := report.OpenInformation([]report.Alert{{Kind: report.KindAcknowledged, At: time.Unix(0, 0)}, {Kind: report.KindCloseReadingFailed, Standing: true}}); got != "" {
		t.Errorf("OpenInformation = %q, want nothing", got)
	}
}
