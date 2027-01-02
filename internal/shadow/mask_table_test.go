package shadow

import (
	"fmt"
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

// Case folding starts only at an account prefix, and the mask keeps the
// original ending (docs/manual/operator.md, "Checking the switch").
func TestMaskServiceAccountCase(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"du0000001 df0000002 u0000003", "<account …01> <account …02> <account …03>"},
		{"π/dU00004.Df00005/dF00006", "π/<account …04>.<account …05>/<account …06>"},
		{"DU12345a678 du12345A679", "<account …78> <account …79>"},
		{"dU12345a7", "<account …a7>"},
		{"du1abcd Df1a23b du12345a678b", "<account …cd> <account …3b> <account …8b>"},
		{"DU0000001end", "<account …01>end"},
		{"du123 df1234 u000001 duX0000001 ab12345 schedule2027", "du123 df1234 u000001 du<account …01> ab12345 schedule2027"},
		{"prefixdu0000001 prefixdf0000002 prefixu0000003", "prefixdu0000001 prefixdf0000002 prefixu0000003"},
	} {
		if got := MaskService(tc.text); got != tc.want {
			t.Errorf("MaskService(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// An escape ends before the next account starts, in either case
// (docs/manual/shadow-replay.md, "What it never prints").
func TestMaskServiceEscapedAccounts(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{`\u1234567.log`, `\<account …67>.log`},
		{`\U0000001copy.log`, `\<account …01>copy.log`},
		{`\\u1234567.log`, `\\<account …67>.log`},
		{`\\du0000001`, `\\<account …01>`},
		{`\\U0001F600`, `\\<account …01>F600`},
		{`\\\U0001F600`, `\\\<account …01>F600`},
		{`\DU0000001end`, `\<account …01>end`},
		{`\\ndu0000001`, `\\n<account …01>`},
		{`\\qdu0000001`, `\\<account …01>`},
		{`\qdu123`, `\qdu123`},
		{`\qdu0000001`, `\<account …01>`},
		{`\qDf12345a7`, `\<account …a7>`},
		{`\ud83d\ude00du0000001`, `\ud83d\<account …01>`},
		{`\nDU12345`, `\n<account …45>`},
		{`\u2028DU1234567`, `\u2028<account …67>`},
		{`\ndU12345`, `\n<account …45>`},
		{`\u2028du1234567`, `\u2028<account …67>`},
		{`\x1DF0000001end`, `\x1<account …01>end`},
		{`\xDF1234567.log`, `\x<account …67>.log`},
		{`\uAB12345.log`, `\u<account …45>.log`},
		{`\ude00u1234567copy.log`, `\<account …py>.log`},
		{`\qu1234567copy.log`, `\<account …py>.log`},
	} {
		if got := MaskService(tc.text); got != tc.want {
			t.Errorf("MaskService(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// Quoting a command can turn a backspace and the rest of a word into
// an apparent service label (docs/manual/operator.md, "Checking the switch").
func TestMaskServiceQuotedLabels(t *testing.T) {
	for _, label := range []string{"build ", "boost/1.53.0+"} {
		for _, prefix := range []string{"\b" + label[1:], `\` + label} {
			id := "df0" + strings.Repeat("a", 35) + "34"
			text := fmt.Sprintf("operator: unknown command %q", prefix+id)
			want := fmt.Sprintf("operator: unknown command %q", prefix+"<account …34>")
			if got := MaskService(text); got != want {
				t.Errorf("MaskService(%q) = %q, want %q", text, got, want)
			}
		}
	}
}

// Only the formats the service prints identify hex as a key, order,
// build or digest (docs/manual/operator.md, "Checking the switch").
func TestMaskServiceKeepsHexStartingWithDF(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		size   int
	}{
		{"incomplete-read:boost:2026-03-07T15:00:00Z:delivery:", 16},
		{"tw-", 24},
		{"build ", 40},
		{"sha256:", 64},
		{`\nsha256:`, 64},
		{`\u2028tw-`, 24},
	} {
		hex := "df00001" + strings.Repeat("a", tc.size-8) + "9"
		text := tc.prefix + hex + " DU0000001"
		if got, want := MaskService(text), tc.prefix+hex+" <account …01>"; got != want {
			t.Errorf("MaskService(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestMaskServiceLongDFAccounts(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"-dirty-df1234567890", "-dirty-<account …90>"},
		{"logs:delivery:df12345678901234.log", "logs:delivery:<account …34>.log"},
		{"incomplete-read:boost:2026-99-99T25:61:61Z:delivery:df12345678901234",
			"incomplete-read:boost:2026-99-99T25:61:61Z:delivery:<account …34>"},
		{"build v0.1.375-5-dirty-df1234567890", "build v0.1.375-5-dirty-<account …90>"},
		{`\\ntw-df1234567890123456789012`, `\\ntw-<account …12>`},
	} {
		if got := MaskService(tc.text); got != tc.want {
			t.Errorf("MaskService(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}

	for _, size := range []int{16, 17, 24, 40, 64, 65} {
		id := "df" + strings.Repeat("1", size-4) + "34"
		for _, prefix := range []string{"", "account ", `-account "`, "recon@", "operator.alert.acknowledged:"} {
			if got, want := MaskService(prefix+id), prefix+"<account …34>"; got != want {
				t.Errorf("MaskService(%q) = %q, want %q", prefix+id, got, want)
			}
		}
	}
	for _, prefix := range []string{"sha256:", "tw-", "build ", "path/", "dirty-"} {
		if got, want := MaskService(prefix+"df12345678901234"), prefix+"<account …34>"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	for _, prefix := range []string{"notw-", "account ", "recon@", "log/"} {
		id := "df00001" + strings.Repeat("a", 16) + "9"
		if got, want := MaskService(prefix+id), prefix+"<account …a9>"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// The candidate's tree fingerprint distinguishes dirty builds at one
// commit (scripts/build-stamp.sh, ADR 0027).
func TestWriteReportKeepsDirtyBuildFingerprint(t *testing.T) {
	for _, build := range []string{
		"abc1234-dirty-df1234567890",
		"v0.1.375-dirty-df1234567890",
		"v0.1.375-5-g58863d011-dirty-df1234567890",
	} {
		var out strings.Builder
		if _, err := WriteReport(&out, build, nil); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := strings.Cut(out.String(), "\n"); got != "shadow replay of build "+build+" against 0 durable log(s)" {
			t.Errorf("lost build stamp in %q", got)
		}
	}
	// An engine error quotes the stamp.
	quoted := `engine: the durable log was recorded by build "v0.1.375-5-g58863d011-dirty-df1234567890", not`
	if got := MaskService(quoted); got != quoted {
		t.Errorf("lost quoted build stamp: %q", got)
	}
	if got := MaskService("account df1234567890"); got != "account <account …90>" {
		t.Errorf("account outside the stamp: %q", got)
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

// Service output recognises the shared upper-case shapes inside words
// without losing the inbox timestamp (docs/manual/operator.md, "Checking
// the switch").
func TestMaskServiceInWordShapes(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"runU0000001.log", "run<account …01>.log"},
		{"runU00000012x", "run<account …12>x"},
		{"runU000001.log", "run<account …01>.log"},
		{"runAB12345.log", "run<account …45>.log"},
		{"runX123456789.log", "run<account …89>.log"},
		{"runU1234end", "run<account …34>end"},
		{"runXU12345y", "run<account …45>y"},
		{"runAB12345X123456y", "run<account …45><account …56>y"},
		{"20261017T143005Z-operator.kill-switch.json", "20261017T143005Z-operator.kill-switch.json"},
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
	digest := "sha256:3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9adfe41130af"
	if n := len(strings.TrimPrefix(digest, "sha256:")); n != 64 {
		t.Fatalf("sha256 fixture has %d hex characters, want 64", n)
	}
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
