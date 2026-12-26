package report_test

import (
	"errors"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestAChannelTheReporterCannotUseIsAnUrgentAlertOnTheOthers: a channel
// whose secret is empty or malformed is set aside and the others still
// deliver (ADR 0019, "Alerting": an alert is a safety requirement), so the
// alert names the channel and why, and goes out on the channels that work.
// The key is the account, the channel and the problem, so one problem is one
// incident and a different one is another.
func TestAChannelTheReporterCannotUseIsAnUrgentAlertOnTheOthers(t *testing.T) {
	at := time.Date(2024, time.January, 2, 21, 0, 0, 0, time.UTC)
	a := report.ChannelRefusedAlert("joint", "pushover", errors.New("TI_PUSHOVER_APP_TOKEN is empty"), at)
	if a.Kind != report.KindChannelRefused || a.Severity != report.Urgent || a.AccountID != "joint" || !a.At.Equal(at) || a.Repeat {
		t.Errorf("alert = %+v", a)
	}
	if !contains(a.Title, "pushover") || !contains(a.Body, "TI_PUSHOVER_APP_TOKEN is empty") || !contains(a.Body, "other channels") {
		t.Errorf("alert = %+v, want the channel, the reason and that the other channels still deliver", a)
	}
	// The file rests on disk only encrypted and is edited with ti-secrets
	// (server.md, "Where the secrets live").
	if !contains(a.Body, "`sudo ti-secrets edit secrets.env`") || contains(a.Body, "/etc/trend-investing/secrets.env)") {
		t.Errorf("body %q, want the command that edits the encrypted secrets file, not a plaintext path", a.Body)
	}
	if b := report.ChannelRefusedAlert("joint", "ntfy", errors.New("TI_PUSHOVER_APP_TOKEN is empty"), at); b.Key == a.Key {
		t.Error("two channels share a key")
	}
	if b := report.ChannelRefusedAlert("joint", "pushover", errors.New("other"), at); b.Key == a.Key {
		t.Error("two problems share a key")
	}
	if b := report.ChannelRefusedAlert("joint", "pushover", errors.New("TI_PUSHOVER_APP_TOKEN is empty"), at.Add(time.Hour)); b.Key != a.Key {
		t.Error("the same problem on a later run is a new key")
	}
}

// A channel set aside because its records in the state file are refused is
// not a secrets fault: the alert keeps the same title (one manual row finds
// it) but tells the owner to keep the state file, not to edit the secrets
// (alerts and dashboard, "What can go wrong").
func TestAChannelSetAsideForItsRecordsGivesTheRecordsAdvice(t *testing.T) {
	at := time.Date(2024, time.January, 2, 21, 0, 0, 0, time.UTC)
	reason := errors.New("its records in the state file are refused")
	a := report.ChannelRecordsRefusedAlert("joint", "github-issues", reason, at)
	if a.Kind != report.KindChannelRefused || a.Severity != report.Urgent || a.AccountID != "joint" || !a.At.Equal(at) || a.Repeat {
		t.Errorf("alert = %+v", a)
	}
	if a.Title != report.ChannelRefusedAlert("joint", "github-issues", reason, at).Title || !contains(a.Body, reason.Error()) || !contains(a.Body, "other channels") {
		t.Errorf("alert = %+v, want the set-aside title, the reason and that the other channels still deliver", a)
	}
	if contains(a.Body, "secrets file") || contains(a.Body, "ti-secrets") || !contains(a.Body, "The secrets are not at fault") || !contains(a.Body, "keep the state file") {
		t.Errorf("body %q, want the state file kept and no secrets advice", a.Body)
	}
	if b := report.ChannelRecordsRefusedAlert("joint", "github-issues", reason, at.Add(time.Hour)); b.Key != a.Key {
		t.Error("the same problem on a later run is a new key")
	}
}

// A name given twice in -channel is said as what it is, with what to take out,
// and is one incident per account and name (alerts and dashboard, "Where
// alerts go").
func TestARepeatedChannelNameIsAnUrgentAlertNamingTheExtraEntry(t *testing.T) {
	at := time.Date(2024, time.January, 2, 21, 0, 0, 0, time.UTC)
	a := report.ChannelRepeatedAlert("joint", "ntfy", errors.New("named twice"), at)
	if a.Kind != report.KindChannelRefused || a.Severity != report.Urgent || a.AccountID != "joint" || !a.At.Equal(at) || a.Repeat {
		t.Errorf("alert = %+v", a)
	}
	if !contains(a.Title, "-channel names ntfy more than once") || !contains(a.Body, "named twice") || !contains(a.Body, "Remove the extra ntfy entry") {
		t.Errorf("alert = %+v, want the name, the reason and the remedy", a)
	}
	if b := report.ChannelRepeatedAlert("joint", "pushover", errors.New("named twice"), at); b.Key == a.Key {
		t.Error("two names share a key")
	}
	if b := report.ChannelRepeatedAlert("joint", "ntfy", errors.New("named twice"), at.Add(time.Hour)); b.Key != a.Key {
		t.Error("the same repeat on a later run is a new key")
	}
}
