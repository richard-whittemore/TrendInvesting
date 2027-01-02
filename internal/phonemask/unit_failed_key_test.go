package phonemask

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// invocationWithShapes is a synthetic systemd invocation ID whose upper-cased
// reading holds account shapes (DF4567A89BCDEF, F0123456789), so only the
// unit-failure key's exemption keeps it readable.
const invocationWithShapes = "0123df4567a89bcdef0123456789abcd"

// unitFailedAt is the fixed time of the synthetic unit-failure alerts.
var unitFailedAt = time.Date(2026, 10, 12, 22, 0, 0, 0, time.UTC)

// TestUnitFailedKeyInvocationStaysReadable: the invocation ID in a failed
// unit's key is systemd's 32 lower-case hex digits, not account data, so the
// phone copy keeps the key, and the key in the text, whole
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func TestUnitFailedKeyInvocationStaysReadable(t *testing.T) {
	if len(invocationWithShapes) != 32 {
		t.Fatalf("the synthetic invocation has %d digits", len(invocationWithShapes))
	}
	a := report.UnitFailedAlert("host", "ti-data@roth-ira.service", invocationWithShapes, "stopped", unitFailedAt)
	a.Body += "\nAlert: " + a.Key + " (" + a.AccountID + ")"
	got := Redact(a, "DU0000001")
	if got.Key != a.Key {
		t.Errorf("the key went as %q, want %q", got.Key, a.Key)
	}
	if got.Body != a.Body || got.Title != a.Title || got.PublicBody != a.PublicBody || got.AccountID != a.AccountID {
		t.Errorf("the alert went as %+v, want it unchanged: %+v", got, a)
	}
}

// TestUnitFailedKeyNearMissesStayMasked: only the exact key shape is exempt,
// and only its invocation token; a configured account, an upper-case shape or
// an account in the unit name is still masked (fail closed,
// docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func TestUnitFailedKeyNearMissesStayMasked(t *testing.T) {
	const unit = "ti-data.service"
	for _, tc := range []struct {
		name, text string
		configured []string
	}{
		{"31 hex digits", "unit-failed:" + unit + "/" + invocationWithShapes[:31], nil},
		{"33 hex digits", "unit-failed:" + unit + "/" + invocationWithShapes + "e", nil},
		{"upper-case hex", "unit-failed:" + unit + "/" + strings.ToUpper(invocationWithShapes), nil},
		{"one upper-case pair", "unit-failed:" + unit + "/0123DF4567a89bcdef0123456789abcd", nil},
		{"account after the invocation", "unit-failed:" + unit + "/" + invocationWithShapes + "DU1234567", nil},
		{"account after a dash", "unit-failed:" + unit + "/" + invocationWithShapes + "-du1234567", nil},
		{"account in the unit name", "unit-failed:ti-data@du1234567.service/0123abcd4567efab0123abcd4567efab", nil},
		{"not a service", "unit-failed:ti-data.timer/" + invocationWithShapes, nil},
		{"no ti- unit", "unit-failed:data.service/" + invocationWithShapes, nil},
		{"word before the key", "xunit-failed:" + unit + "/" + invocationWithShapes, nil},
		{"escape before the key", `\nunit-failed:` + unit + "/" + invocationWithShapes, nil},
		{"no key at all", "run " + invocationWithShapes, nil},
		{"slash only", unit + "/" + invocationWithShapes, nil},
		{"configured account in the invocation", "unit-failed:" + unit + "/0123abcd4567efab0df0a1b2c3567efa", []string{"DF0A1B2C3"}},
		{"template with no instance", "unit-failed:ti-@.service/" + invocationWithShapes, nil},
		{"doubled at sign", "unit-failed:ti-engine@@boost.service/" + invocationWithShapes, nil},
		{"unknown unit", "unit-failed:ti-unknown.service/" + invocationWithShapes, nil},
		{"instance starting with a dash", "unit-failed:ti-data@-ira.service/" + invocationWithShapes, nil},
		{"upper-case instance", "unit-failed:ti-data@Roth.service/" + invocationWithShapes, nil},
		{"text after the key", "unit-failed:" + unit + "/" + invocationWithShapes + " run", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(report.Alert{Key: tc.text, Kind: report.KindUnitFailed, Body: "Alert: " + tc.text}, tc.configured...)
			if got.Key != report.Redacted {
				t.Errorf("the key %q went as %q, want %q", tc.text, got.Key, report.Redacted)
			}
			if want := "Alert: " + report.Redacted; got.Body != want {
				t.Errorf("the body %q went as %q, want %q", "Alert: "+tc.text, got.Body, want)
			}
		})
	}
}

// TestUnitFailedKeyAnyInvocationStaysReadable: whatever 32 lower-case hex
// digits systemd draws, the failed unit's key and its Pushover line reach the
// phone unchanged (docs/manual/alerts-and-dashboard.md, "Account numbers on
// the phone"). The seed is fixed so a failure repeats.
func TestUnitFailedKeyAnyInvocationStaysReadable(t *testing.T) {
	r := rand.New(rand.NewPCG(2836, 1))
	units := []string{"ti-data.service", "ti-data@roth-ira.service", "ti-engine@boost.service", "ti-adapter-boost.service", "ti-gateway.service"}
	for i := range 10000 {
		invocation := fmt.Sprintf("%016x%016x", r.Uint64(), r.Uint64())
		a := report.UnitFailedAlert("host", units[i%len(units)], invocation, "stopped", unitFailedAt)
		a.Body += "\nAlert: " + a.Key + " (host)"
		got := Redact(a)
		if got.Key != a.Key || got.Body != a.Body {
			t.Fatalf("invocation %s: the key went as %q and the body as %q", invocation, got.Key, got.Body)
		}
	}
}

// TestUnitFailedKeyExemptOnlyForTheAlertsOwnKey: only a failed unit's alert
// keeps its own key's invocation ID readable, and only where that exact key
// is written as a whole word: an ASCII letter, digit or backslash just before
// or just after it makes a longer word, so an escape such as \n on either
// side does too. A key-shaped
// string anywhere else, such as a delivery ID or another run's key quoted in
// a journal line, gets the normal check (fail closed,
// docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func TestUnitFailedKeyExemptOnlyForTheAlertsOwnKey(t *testing.T) {
	const other = "unit-failed:ti-data.service/0123456789abcdef0123456df1234567"
	own := report.UnitFailedAlert("host", "ti-data.service", invocationWithShapes, "stopped", unitFailedAt)
	for _, tc := range []struct {
		name     string
		alert    report.Alert
		keepKey  bool
		readable string
		hidden   []string
		body     string
	}{
		{"another kind quoting a key shape", report.Alert{Kind: "incomplete-read", Key: "incomplete-read:boost:delivery", Title: "read " + other, Body: "delivery " + other}, true, "", []string{"df1234567"}, ""},
		{"another kind with a key-shaped key", report.Alert{Kind: "incomplete-read", Key: other, Body: "Alert: " + other}, false, "", []string{"df1234567"}, "Alert: " + report.Redacted},
		{"another run's key in the reason", withBody(own, "journal: "+other+"\nAlert: "+own.Key), true, own.Key, []string{"df1234567"}, ""},
		{"a hex word after the key", withBody(own, "Alert: "+own.Key+" run 0000000000000000000000f1234567ab"), true, own.Key, []string{"f1234567"}, ""},
		{"the key run into a word", withBody(own, "Alert: "+own.Key+"du1234567"), true, "", []string{"du1234567", invocationWithShapes}, ""},
		{"a letter before the key", withBody(own, "Alert: x"+own.Key), true, "", []string{invocationWithShapes}, ""},
		{"a digit before the key", withBody(own, "Alert: 7"+own.Key), true, "", []string{invocationWithShapes}, ""},
		{"an escape before the key", withBody(own, `Alert: \n`+own.Key), true, "", []string{invocationWithShapes}, ""},
		{"a backslash before the key", withBody(own, `Alert: \`+own.Key), true, "", []string{invocationWithShapes}, ""},
		{"a digit after the key", withBody(own, "Alert: "+own.Key+"7"), true, "", []string{invocationWithShapes}, ""},
		{"an escape after the key", withBody(own, "Alert: "+own.Key+`\n`), true, "", []string{invocationWithShapes}, ""},
		{"a backslash after the key", withBody(own, "Alert: "+own.Key+`\`), true, "", []string{invocationWithShapes}, ""},
		{"the key whole beside one run into an escape", withBody(own, "Alert: "+own.Key+" "+own.Key+`\n`), true, "Alert: " + own.Key + " ", []string{own.Key + `\n`}, ""},
		{"the key whole beside one run into a backslash", withBody(own, "Alert: "+own.Key+" "+own.Key+`\`), true, "Alert: " + own.Key + " ", []string{own.Key + `\`}, ""},
		{"the key whole beside a prefixed one", withBody(own, "Alert: "+own.Key+" x"+own.Key), true, "Alert: " + own.Key + " ", []string{" x" + own.Key}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.alert)
			if want := map[bool]string{true: tc.alert.Key, false: report.Redacted}[tc.keepKey]; got.Key != want {
				t.Errorf("the key %q went as %q, want %q", tc.alert.Key, got.Key, want)
			}
			if tc.body != "" && got.Body != tc.body {
				t.Errorf("the body %q went as %q, want %q", tc.alert.Body, got.Body, tc.body)
			}
			text := got.Title + "\n" + got.Body
			if tc.readable != "" && !strings.Contains(text, tc.readable) {
				t.Errorf("want %q readable in %q", tc.readable, text)
			}
			for _, h := range tc.hidden {
				if strings.Contains(text, h) {
					t.Errorf("%q reached the phone in %q", h, text)
				}
			}
		})
	}
}

// withBody is a copy of a with its body replaced.
func withBody(a report.Alert, body string) report.Alert {
	a.Body = body
	return a
}
