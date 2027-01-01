package shadow

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid/accountidtest"
)

// The service masks account numbers even inside words and withholds every
// character of a JSON account_id (docs/manual/operator.md, "Checking the switch").
func TestMaskServiceAccounts(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"aU000000003bDU0000004c", "a<account …03>b<account …04>c"},
		{`{"account_id":"DU0000001"} U0000002`, `{"account_id":"<account>"} <account …02>`},
	} {
		if got := MaskService(tc.text); got != tc.want {
			t.Errorf("service output for %q = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// TestMaskFollowsTheSharedAccountTable: the replay's report masks every
// account number the alerts and the adapter mask, from the one shared table,
// and leaves the table's other words alone
// (docs/manual/shadow-replay.md, "What it never prints").
func TestMaskFollowsTheSharedAccountTable(t *testing.T) {
	cases, err := accountidtest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got := Mask(c.In)
		for _, id := range c.IDs {
			if strings.Contains(got, id) {
				t.Errorf("Mask(%q) = %q still holds %s", c.In, got, id)
			}
		}
		if len(c.IDs) == 0 && got != c.In {
			t.Errorf("Mask(%q) = %q, want it unchanged", c.In, got)
		}
	}
}

// The service reads the account shapes upper-cased, so a number typed or
// copied in lower case is masked too, and keeps the original's last two
// characters (docs/manual/operator.md, "Checking the switch").
func TestMaskServiceReadsAccountShapesUpperCased(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"", ""},
		{"du0000001", "<account …01>"},
		{"-account du0000001 key recon@Du0000002", "-account <account …01> key recon@<account …02>"},
		{"boost/rundu0000003.log xdfx00000ab y", "boost/run<account …03>.log x<account …ab> y"},
		{"au000000004b", "a<account …04>b"},
		{`reason "\ndu0000005"`, `reason "\n<account …05>"`},
		// An escape strconv cannot parse fails closed: the whole run after
		// the backslash is masked when any tail of it is account-shaped.
		{`\du0000008 \qDU0000009 \qfoo`, `\<account …08> \<account …09> \qfoo`},
		// Non-ASCII bytes keep their length, so every span stays aligned:
		// strings.ToUpper turns the two-byte ı into the one-byte I.
		{"ııı du0000006 ß", "ııı <account …06> ß"},
		{"éxdu0000007ü", "éx<account …07>ü"},
		{"duplicate duration xu000001y u000002", "duplicate duration xu000001y <account …02>"},
	} {
		if got := MaskService(tc.text); got != tc.want {
			t.Errorf("MaskService(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// Inside a longer word the service masks only DU or DF runs and a U with
// seven or more digits; a U with six digits inside a word stays readable
// (docs/manual/operator.md, "Checking the switch").
func TestMaskServiceInWordShapes(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"runU0000001.log", "run<account …01>.log"},
		{"runU00000012x", "run<account …12>x"},
		{"runU000001.log", "runU000001.log"},
		{"xDU0000002y xDF0000003y", "x<account …02>y x<account …03>y"},
	} {
		if got := MaskService(tc.text); got != tc.want {
			t.Errorf("MaskService(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// upperASCII keeps every byte offset: only a to z change
// (docs/manual/operator.md, "Checking the switch").
func TestUpperASCIIKeepsOffsets(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"du0000001", "DU0000001"},
		{"aZ9_-", "AZ9_-"},
		{"ıßéü\x00\xff", "ıßéü\x00\xff"},
	} {
		got := upperASCII(tc.in)
		if got != tc.want || len(got) != len(tc.in) {
			t.Errorf("upperASCII(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Copied log names and failure details enter the report together, and are
// masked as service output is (docs/manual/shadow-replay.md, "What it never
// prints").
func TestReportMasksAccountsInsidePathsAndIDs(t *testing.T) {
	var out strings.Builder
	log := LogReport{Name: "boost/runDU0000001.log", Failure: "refused recon-xDF0000002 for du0000003"}
	if _, err := WriteReport(&out, "candidate", []LogReport{log}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, digits := range []string{"0000001", "0000002", "0000003"} {
		if strings.Contains(got, digits) {
			t.Errorf("the report holds %s: %s", digits, got)
		}
	}
	for _, want := range []string{"boost/run<account …01>.log", "recon-x<account …02>", "for <account …03>"} {
		if !strings.Contains(got, want) {
			t.Errorf("the report lacks %q: %s", want, got)
		}
	}
}
