package main

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// What a host name with digit runs looks like on each channel: the owner's
// own ntfy page names the host as the machine gives it, and the alert issue,
// public text, removes it whole (docs/manual/alerts-and-dashboard.md, "Alerts
// as GitHub Issues", "What is kept out": "this server's own names, and every
// figure"). Tests that replace the process-wide lookup must run serially.

// cloudHost is a cloud provider's default host name, its address in digit
// runs; runnerHost is a CI runner's. Both are synthetic.
const (
	cloudHost  = "ip-172-26-1-23"
	runnerHost = "runnervm0bzw9"
)

// withHost sets the host-name lookup the reporter's pages read to name.
func withHost(t *testing.T, name string) {
	t.Helper()
	saved := osHostname
	osHostname = func() (string, error) { return name, nil }
	t.Cleanup(func() { osHostname = saved })
}

// issueLiterals is the host's names as the issues channel gives them to its
// Redactor (hostLiterals): the full name and the part before the first dot.
// hostLiterals reads the machine's own name, not the osHostname seam, so the
// test builds the same list from the name it set.
func issueLiterals(name string) []string {
	short, _, _ := strings.Cut(name, ".")
	return []string{name, short}
}

// Pins that the clock page on the owner's own ntfy server names a host with
// digit runs as given: phone masking removes only account-shaped words
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone"), and
// the issue's removal of this server's names ("Alerts as GitHub Issues",
// "What is kept out") is for the issue alone.
func TestTheOwnersClockPageShowsADigitHostNameAsGiven(t *testing.T) {
	withHost(t, cloudHost)
	r := &relay{sent: map[string][]string{}}
	failingTwice(t, r, t.TempDir(), newStandInCheck(t), t0.Add(time.Hour))
	var page string
	for _, m := range r.to("ntfy.private.test") {
		if strings.Contains(m, "-7s") {
			page = m
		}
	}
	if page == "" {
		t.Fatalf("no clock page reached the owner's ntfy: %v", r.to("ntfy.private.test"))
	}
	if want := cloudHost + ": the server's clock failed its check"; !strings.Contains(page, want) {
		t.Errorf("the page does not name the host as given, want %q in:\n%s", want, page)
	}
	if strings.Contains(page, report.Redacted) {
		t.Errorf("the owner's page holds %s:\n%s", report.Redacted, page)
	}
}

// loneOne is the digit run "1" standing as a number of its own.
var loneOne = regexp.MustCompile(`(^|\D)1(\D|$)`)

// Pins that the alert issue for a clock page and for a failed unit removes
// this server's names whole, a cloud default name with digit runs and a CI
// runner's name alike, leaving no part or digit run of either and showing
// [redacted] in its place, and that every account id in the alert or the
// evidence stays masked beside them (docs/manual/alerts-and-dashboard.md,
// "Alerts as GitHub Issues", "What is kept out").
func TestAnAlertIssueRemovesTheHostNameWholeAndEveryAccountID(t *testing.T) {
	for _, c := range []struct {
		host      string
		fragments []string
	}{
		{cloudHost, []string{cloudHost, "ip-172", "ip-", "172", "26", "23"}},
		{runnerHost, []string{runnerHost, "runnervm", "bzw", "0bzw9"}},
	} {
		t.Run(c.host, func(t *testing.T) {
			withHost(t, c.host)
			at := t0.Add(time.Hour)
			alerts := []report.Alert{
				report.ClockDriftAlert(hostName(), report.ClockCheck{At: at, Output: clockFailure + " Account DU1234567 on " + hostName() + "."}, 2),
				report.UnitFailedAlert(hostName(), "ti-engine@joint.service", "inv-1", "engine: account U1234567 refused on "+hostName(), at),
			}
			for _, a := range alerts {
				tr := &fakeTracker{}
				s := &issuesSender{tracker: tr, redactor: report.NewRedactor(append([]string{"topic-secret"}, issueLiterals(hostName())...))}
				s.evidence = func() string { return "order refused for DF1234567 and U1234567 on " + hostName() }
				if err := s.send(a, 0); err != nil {
					t.Fatal(err)
				}
				i := tr.issues[0]
				// The hidden key line is a hash of the key, its hex digits no
				// figure; only the words the issue shows are read.
				body, _, _ := strings.Cut(i.body, "<!-- ti-alert-key:")
				public := i.title + "\n" + body
				for _, leak := range append(c.fragments, "DU1234567", "DF1234567", "U1234567", "1234567") {
					if strings.Contains(public, leak) {
						t.Errorf("%s: the issue holds %q:\n%s", a.Kind, leak, public)
					}
				}
				if c.host == cloudHost && loneOne.MatchString(public) {
					t.Errorf("%s: the issue holds the host's digit run 1:\n%s", a.Kind, public)
				}
				if !strings.HasPrefix(i.title, report.Redacted+":") {
					t.Errorf("%s: the title does not show %s for the host: %q", a.Kind, report.Redacted, i.title)
				}
			}
		})
	}
}
