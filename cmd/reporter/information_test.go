package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The delivery of an alert for information, run after run: sent once, shown
// in the daily summary while it is open, and replaced by an alert that needs
// action when its situation worsens (alerts-and-dashboard.md, "Action needed
// or for information").

const pendingTitle = "reconciliation pending-cash-read"

// decidedCash is pendingCashEntries with the pending difference decided:
// explained, or unexplained with the account Degraded on cash.
func decidedCash(t *testing.T, explained bool) []journal.Entry {
	t.Helper()
	at := t0
	obs := event.ReconciliationPayload{
		AccountID: "joint", ReconciliationID: "close:later", Trigger: event.ReconciliationTriggerMorning, AsOf: at,
		Unreadable: []string{}, Positions: []event.AccountPosition{}, TotalCash: 1500, Currency: "USD",
	}
	p := event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "close:r", InputID: "reconciliation", AnchorID: "snap",
		Classification: event.ReconciliationExplained, Action: event.ReconciliationActionContinue, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 150000, Observed: 150000, Explanations: []string{"cash-movement:1"}, Explained: true}},
		Detail:     "explained: the reader has since recorded it",
	}
	if !explained {
		p.Classification, p.Action = event.ReconciliationUnexplained, event.ReconciliationActionDegrade
		p.Components = []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 150000, Residual: 50000, Explanations: []string{}}}
		p.ScopeCashComponents = []string{event.ReconciliationComponentCash}
		p.Detail = "unexplained: total cash"
	}
	result := envelope(t, 7, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "decision", at, p)
	result.CausationID = "later"
	out := append(pendingCashEntries(t),
		journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.ReconciliationEventType, event.ReconciliationSchemaVersion, "later", at, obs)},
		journal.Entry{Kind: journal.KindDecision, Envelope: result})
	if !explained {
		state := envelope(t, 8, event.EngineStateEventType, event.EngineStateScopedVersion, "degraded", at, event.EngineStatePayload{
			State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "cash",
			ScopeCashComponents: []string{event.ReconciliationComponentCash},
		})
		state.CausationID = "later"
		out = append(out, journal.Entry{Kind: journal.KindDecision, Envelope: state})
	}
	return out
}

// informationFiring runs the reporter once over entries, as journalFiring
// does, with the channels' transport and more flags.
func informationFiring(t *testing.T, r http.RoundTripper, dir string, entries []journal.Entry, at time.Time, extra ...string) error {
	t.Helper()
	path := writeRun(t, dir, entries)
	if err := os.Chtimes(path, t0, t0); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents"}, extra...)
	return run(args, withPushover, func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: r})
}

// TestAnAlertForInformationIsSentOnceAndListedInTheDailySummary: no firing
// after the first repeats it (each firing loads the state file afresh, as a
// restarted reporter does), and the day's summary names it as open; once it
// is explained the summary names it no more.
func TestAnAlertForInformationIsSentOnceAndListedInTheDailySummary(t *testing.T) {
	r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
	entries := pendingCashEntries(t)
	for _, after := range []time.Duration{time.Hour, 90 * time.Minute, 2 * time.Hour, 14 * time.Hour} {
		if err := informationFiring(t, r, dir, entries, t0.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := count(r.to(host), pendingTitle); n != 1 {
			t.Errorf("%s took the alert for information %d times, want once", host, n)
		}
	}
	summary := func(entries []journal.Entry, dir string) string {
		t.Helper()
		r := &relay{sent: map[string][]string{}}
		if err := informationFiring(t, r, dir, entries, t0.Add(15*time.Hour), "-summary"); err != nil {
			t.Fatal(err)
		}
		for _, m := range r.to(ntfyHost) {
			if strings.Contains(m, "daily summary 2024") {
				return m
			}
		}
		t.Fatalf("no summary in %v", r.to(ntfyHost))
		return ""
	}
	if got := summary(entries, dir); !strings.Contains(got, "Open for information") || !strings.Contains(got, pendingTitle) {
		t.Errorf("the summary does not list the open alert:\n%s", got)
	}
	if got := summary(decidedCash(t, true), t.TempDir()); strings.Contains(got, "Open for information") {
		t.Errorf("the summary lists an alert that cleared:\n%s", got)
	}
}

// TestASituationThatWorsensIsANewAlertSentAtOnceAndRepeated: neither the
// earlier send of the alert for information nor its acknowledgement holds
// back the page that the account is Degraded.
func TestASituationThatWorsensIsANewAlertSentAtOnceAndRepeated(t *testing.T) {
	for name, acknowledged := range map[string]bool{"sent": false, "sent and acknowledged": true} {
		t.Run(name, func(t *testing.T) {
			r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
			if err := informationFiring(t, r, dir, pendingCashEntries(t), t0.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			entries := decidedCash(t, false)
			if acknowledged {
				ack := event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: alertKey(t, pendingCashEntries(t), report.KindReconciliation), AcknowledgedBy: "owner", AcknowledgedAt: t0.Add(time.Hour)}
				entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 9, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack", t0, ack)})
			}
			for i, after := range []time.Duration{65 * time.Minute, 70 * time.Minute, 95 * time.Minute} {
				if err := informationFiring(t, r, dir, entries, t0.Add(after)); err != nil {
					t.Fatal(err)
				}
				want := []int{1, 1, 2}[i]
				for _, host := range []string{ntfyHost, pdHost} {
					if n := count(r.to(host), "reconciliation unexplained"); n != want {
						t.Errorf("after %v %s took the Degraded alert %d times, want %d", after, host, n, want)
					}
					if n := count(r.to(host), pendingTitle); n != 1 {
						t.Errorf("after %v %s took the alert for information %d times, want once", after, host, n)
					}
				}
			}
		})
	}
}

// refusingHost refuses every request to host while down is set.
type refusingHost struct {
	*relay
	host string
	down bool
}

func (f *refusingHost) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.down && req.URL.Host == f.host {
		return &http.Response{StatusCode: http.StatusBadGateway, Status: "502 Bad Gateway", Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	}
	return f.relay.RoundTrip(req)
}

// TestAFailedSendOfAnAlertForInformationIsTriedAgain: a send that failed is
// not the one send, and only the channel that failed is tried again.
func TestAFailedSendOfAnAlertForInformationIsTriedAgain(t *testing.T) {
	f, dir := &refusingHost{relay: &relay{sent: map[string][]string{}}, host: ntfyHost, down: true}, t.TempDir()
	if err := informationFiring(t, f, dir, pendingCashEntries(t), t0.Add(time.Hour)); err == nil {
		t.Fatal("the failed send is not reported")
	}
	f.down = false
	for _, after := range []time.Duration{65 * time.Minute, 2 * time.Hour} {
		if err := informationFiring(t, f, dir, pendingCashEntries(t), t0.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := count(f.to(host), pendingTitle); n != 1 {
			t.Errorf("%s took the alert %d times, want once", host, n)
		}
	}
}

// TestAnEarlierReportersStateLoadsAndItsPendingAlertStops: a state file in
// which an alert now for information was sent and repeated still loads, and
// the alert is sent no more.
func TestAnEarlierReportersStateLoadsAndItsPendingAlertStops(t *testing.T) {
	r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
	key := alertKey(t, pendingCashEntries(t), report.KindReconciliation)
	state := `{"keys":["incidents|` + key + `","ntfy|` + key + `"],"sent":{"incidents|` + key + `":"2024-01-02T22:00:00Z","ntfy|` + key + `":"2024-01-02T22:00:00Z"},"repeats":{"ntfy|` + key + `":7}}`
	if err := os.WriteFile(filepath.Join(dir, "s.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := informationFiring(t, r, dir, pendingCashEntries(t), t0.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := count(r.to(host), pendingTitle); n != 0 {
			t.Errorf("%s was sent the alert again %d times", host, n)
		}
	}
}

// TestANewChannelIsSentAnOpenAlertForInformationOnce: what is in force is
// not history to a channel that begins after it (ADR 0019, "Alerting").
func TestANewChannelIsSentAnOpenAlertForInformationOnce(t *testing.T) {
	old := channelBaseline
	channelBaseline = func(start time.Time) time.Time { return start }
	t.Cleanup(func() { channelBaseline = old })
	r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
	for _, after := range []time.Duration{time.Hour, 3 * time.Hour} {
		if err := informationFiring(t, r, dir, pendingCashEntries(t), t0.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		label := "joint"
		if host == ntfyHost {
			label = "[redacted]"
		}
		if n := count(r.to(host), report.StateAtStartTitle+label+": "+pendingTitle); n != 1 || count(r.to(host), pendingTitle) != 1 {
			t.Errorf("%s took the open alert %d times, want once: %v", host, n, r.to(host))
		}
	}
}

// TestAnAlertForInformationIsOnePushoverMessageNotAnEmergency: an emergency
// rings every minute until it is acknowledged in the app, so an alert for
// information is sent at high priority, with nothing to do now.
func TestAnAlertForInformationIsOnePushoverMessageNotAnEmergency(t *testing.T) {
	r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
	for _, after := range []time.Duration{time.Hour, 2 * time.Hour} {
		if err := informationFiring(t, r, dir, pendingCashEntries(t), t0.Add(after), "-channel", "pushover"); err != nil {
			t.Fatal(err)
		}
	}
	got := r.to("api.pushover.net")
	if len(got) != 1 || !strings.Contains(got[0], "priority=1") || strings.Contains(got[0], "expire") || !strings.Contains(got[0], "Nothing+now") {
		t.Errorf("pushover took %q, want one high-priority message that says there is nothing to do now", got)
	}
}

// TestAnAlertForInformationClosesItsIssueWhenItClears: it waits for no
// acknowledgement, so its issue stays open while it is and closes, once,
// when its situation is over.
func TestAnAlertForInformationClosesItsIssueWhenItClears(t *testing.T) {
	tr := &fakeTracker{}
	s, seen := newIssues(tr), map[string]bool{}
	alertsOf := func(entries []journal.Entry) []report.Alert {
		t.Helper()
		var envelopes []event.Envelope
		for _, e := range entries {
			envelopes = append(envelopes, e.Envelope)
		}
		alerts, err := report.Alerts(envelopes, "boost")
		if err != nil {
			t.Fatal(err)
		}
		return alerts
	}
	open := alertsOf(pendingCashEntries(t))
	if err := deliver([]sender{s}, open[0], seen, map[string]time.Time{}, map[string]int{}, t0, time.Minute, func() error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	if err := closeAcknowledged([]sender{s}, open, seen); err != nil || !tr.issues[0].open {
		t.Fatalf("the open alert's issue is closed: %v", err)
	}
	for range 2 {
		if err := closeAcknowledged([]sender{s}, alertsOf(decidedCash(t, true)), seen); err != nil {
			t.Fatal(err)
		}
	}
	if tr.issues[0].open || len(tr.issues[0].comments) != 1 {
		t.Errorf("open=%v comments=%d, want closed once", tr.issues[0].open, len(tr.issues[0].comments))
	}
}
