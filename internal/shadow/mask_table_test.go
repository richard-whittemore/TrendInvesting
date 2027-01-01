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

// Copied log names and failure details enter the report together, and are
// masked as service output is (docs/manual/shadow-replay.md, "What it never
// prints").
func TestReportMasksAccountsInsidePathsAndIDs(t *testing.T) {
	var out strings.Builder
	log := LogReport{Name: "boost/runDU0000001.log", Failure: "refused recon-xDF0000002 for DU0000003"}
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

// A lower-case hex digest holding "df" stays whole: the operator compares
// the printed hash against sha256sum by hand (docs/manual/operator.md,
// "Checking the switch").
func TestMaskServiceKeepsLowerCaseDigests(t *testing.T) {
	digest := "sha256:0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9adfe41130af"
	for _, text := range []string{digest, "schedule2027 " + digest + " DU0000001"} {
		got := MaskService(text)
		if !strings.Contains(got, digest) {
			t.Errorf("MaskService(%q) = %q cut the digest", text, got)
		}
	}
	if got := MaskService("x " + digest + " DU0000001"); !strings.HasSuffix(got, " <account …01>") {
		t.Errorf("the account beside the digest was not masked: %q", got)
	}
}
