package phonemask

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

var t0 = time.Date(2024, time.January, 2, 21, 0, 0, 0, time.UTC)

// Check the exact-case passes independently because a folded match can
// overlap a parsed escape (alerts-and-dashboard.md, "Account numbers on the phone").
func checkExactPhonePasses(t *testing.T, text, want string) {
	t.Helper()
	ends := make([]int, len(text))
	accountPasses([]byte(text), func(i, j int) { ends[i] = max(ends[i], j) })
	if got := redactSpans(text, ends); got != want {
		t.Errorf("exact passes on %q: got %q, want %q", text, got, want)
	}
}

// A Go escape ends before the next token. Other words keep their usual
// boundaries (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneAccountBoundariesAfterEscapes(t *testing.T) {
	for _, escape := range []string{`\a`, `\b`, `\f`, `\n`, `\r`, `\t`, `\v`, `\x00`, `\u200b`, `\U000e0001`, `\033`} {
		key := "order:" + escape + "DU0000002"
		body := key + " " + escape + "U0000003 prefixDU0000002 " + escape + "prefixDU0000002"
		got := Redact(report.Alert{Key: key, Body: body})
		checkExactPhonePasses(t, escape+"U0000003", escape+report.Redacted)
		kept := escape
		switch escape {
		case `\a`, `\b`, `\f`, `\n`, `\r`, `\t`, `\v`:
			kept = `\`
		case `\u200b`:
			kept = `\u200`
		}
		want := "[redacted] " + kept + "[redacted] prefix[redacted] " + escape + "prefix[redacted]"
		if got.Key != report.Redacted || got.Body != want {
			t.Errorf("%s: got key %q and body %q, want masked key and %q", escape, got.Key, got.Body, want)
		}
	}
}

// Escapes that strconv cannot parse, such as a JSON surrogate pair or a
// C-style escape, must not let an account number through: masking fails
// closed, and the whole run after the last backslash is masked (internal/accountid,
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountAfterUnparsableEscapes(t *testing.T) {
	for _, escape := range []string{`\ud83d\ude00`, `\U0011ffff`, `\400`, `\0`, `\e`} {
		body := "order " + escape + "DU0000002 and " + escape + "U0000003"
		got := Redact(report.Alert{Body: body}).Body
		if strings.Contains(got, "DU0000002") || strings.Contains(got, "U0000003") {
			t.Errorf("%s: account number reached the phone copy: %q", escape, got)
		}
		kept := escape[:strings.LastIndex(escape, `\`)+1]
		if want := "order " + kept + "[redacted] and " + kept + "[redacted]"; got != want {
			t.Errorf("%s: got %q, want %q", escape, got, want)
		}
	}
}

// A folded account can start in the escape or include the escape's own
// digits (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksOtherAccountShapesAfterEscapes(t *testing.T) {
	for _, tc := range []struct{ escape, exact string }{
		{`\n`, `\n`}, {`\x1f`, `\x1f`}, {`\u2028`, `\u2028`},
		{`\e`, `\`}, {`\ud83d\ude00`, `\ud83d\`},
	} {
		for _, account := range []string{"U0004", "AB00005", "X000000006", "u0004", "aB00005", "dfAbc1234"} {
			text := tc.escape + account
			if accountid.Is(account) {
				checkExactPhonePasses(t, text, tc.exact+report.Redacted)
			}
			kept := tc.exact
			switch {
			case tc.escape == `\u2028`:
				kept = `\[redacted]`
			case text == `\nX000000006`:
				kept = `\`
			case text == `\x1fX000000006`:
				kept = `\x1`
			case account == "u0004" || account == "dfAbc1234":
				kept = tc.escape
			}
			got := Redact(report.Alert{Body: "order " + text + " refused"}).Body
			if want := "order " + kept + "[redacted] refused"; got != want {
				t.Errorf("%s: got %q, want %q", text, got, want)
			}
		}
	}
}

// Shape detection uses ASCII case without changing byte offsets, even when
// the journal names another account (ADR 0028, "Account numbers on the phone"
// in alerts-and-dashboard.md).
func TestPhoneMasksUnconfiguredShapes(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"ſſ df1234567 dU1234567 du1234567 u1234567", "ſſ [redacted] [redacted] [redacted] [redacted]"},
		{"xu0000y xU000007y", "x[redacted]y [redacted]y"},
		{"xdFaBc1234y xduAbcD7", "x[redacted] x[redacted]"},
		{"xaB12345y 0z12345y", "x[redacted]y 0[redacted]y"},
		{"DUPLICATE duplicate dUpLiCaTe due DuTy US up u2 U123 du123 df1234 58863d011ab", "DUPLICATE duplicate dUpLiCaTe due DuTy US up u2 U123 du123 df1234 58863d011ab"},
	} {
		a := report.Alert{Title: tc.text, Body: tc.text, PublicBody: tc.text, AccountID: tc.text}
		for _, accounts := range [][]string{nil, {"DU0000009"}} {
			got := Redact(a, accounts...)
			if got.Title != tc.want || got.Body != tc.want || got.PublicBody != tc.want || got.AccountID != tc.want {
				t.Errorf("accounts %q, text %q: want %q in all fields, got %+v", accounts, tc.text, tc.want, got)
			}
		}
	}
}

// Account shapes count even inside escapes, at their original byte offsets
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneFoldedAccountBoundaries(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{`\\u1234`, `\\[redacted]`},
		{`x\\u1234y`, `x\\[redacted]y`},
		{`C:\\\\u1234 failed`, `C:\\\\[redacted] failed`},
		{`\\\u2028`, `\\\[redacted]`},
		{"\\u1234567", "\\[redacted]"},
		{`\x1dfAbc1234`, `\x1[redacted]`},
		{`\u2028du1234567`, `\[redacted][redacted]`},
		{`\u2028`, `\[redacted]`},
		{`ſ🙂\u1234界aB12345é`, `ſ🙂\[redacted]界[redacted]é`},
		{"adf1234567b", "a[redacted]"},
		{"0ab12345c", "0[redacted]c"},
	} {
		if got := Redact(report.Alert{Body: tc.text}).Body; got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestPhoneMasksKeyAfterLiteralBackslash(t *testing.T) {
	const key = `k:\\u1234`
	got := Redact(report.Alert{Key: key, Body: key})
	if got.Key != report.Redacted || got.Body != report.Redacted {
		t.Errorf("want the whole key masked, got %+v", got)
	}
}

// Account shapes count even in hexadecimal IDs, commits and digests
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountShapesInsideHashes(t *testing.T) {
	for _, n := range []int{32, 40, 64} {
		for _, prefix := range []string{"abcdef", "ABCDEF", "abCdeF"} {
			hash := prefix + strings.Repeat("0", n-len(prefix))
			body := hash + " dfabc" + strings.Repeat("0", n-5)
			// The last two letters and the first nine digits form a match.
			want := prefix[:4] + report.Redacted + hash[len(prefix)+9:] + " [redacted]"
			if got := Redact(report.Alert{Body: body}).Body; got != want {
				t.Errorf("hash and paper ID of length %d: got %q, want %q", n, got, want)
			}
		}
	}
}

// A key ends a word even when its hex digits make the word look like a
// digest (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountsBesideHexKey(t *testing.T) {
	for _, account := range []string{"ab12345", "Ab12345"} {
		for _, n := range []int{32, 40, 64} {
			padding := strings.Repeat("a", n-len(account))
			before, after := padding+":U1234", "U1234:"+padding
			for _, a := range []report.Alert{
				{Key: before, Body: account + before},
				{Key: after, Body: after + account},
			} {
				if got := Redact(a); got.Key != report.Redacted || got.Body != "[redacted][redacted]" {
					t.Errorf("body %q: want the account and key masked, got %+v", a.Body, got)
				}
			}
		}
	}
}

// A backslash at the end of a key cannot hide a following account
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountAfterKeyEndingInBackslash(t *testing.T) {
	const key = `k:U1234\`
	got := Redact(report.Alert{Key: key, Body: key + "u1234"})
	if got.Key != report.Redacted || got.Body != "[redacted][redacted]" {
		t.Errorf("want the key and following account masked separately, got %+v", got)
	}
}

// A hex word can contain more than one account, even if only one appears
// in the journal (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountsBesideConfiguredAccountInHex(t *testing.T) {
	const padding = "aaaaaaaaaaaaaaaa"
	for _, other := range []string{"ab123456", "aB123456"} {
		for _, word := range []string{other + "cd123456", "cd123456" + other} {
			body := word + padding
			if got := Redact(report.Alert{Body: body}, "CD123456").Body; got != "[redacted][redacted]"+padding {
				t.Errorf("%q: want both accounts masked, got %q", body, got)
			}
		}
	}
}

func TestPhoneMasksMixedCaseKeyAndAdjacentAccount(t *testing.T) {
	const key = "delivery:duAbcD7"
	got := Redact(report.Alert{Key: key, Body: "ſ " + key + " aB12345" + key})
	if got.Key != report.Redacted || got.Body != "ſ [redacted] [redacted][redacted]" {
		t.Errorf("want the whole key and adjacent account masked, got %+v", got)
	}
}

// An IBKR number glued inside a word, such as a delivery ID, is masked
// even when no journal has named the configured account (internal/accountid,
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountInsideWordsWithoutJournal(t *testing.T) {
	got := Redact(report.Alert{Body: "delivery xDU1234567y and aU7654321b and DF0000004z"}).Body
	if want := "delivery x[redacted] and [redacted]b and [redacted]"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A redacted key leaves the rest of the text masked as it would be without
// the key: a whole-token account longer than the in-word live match is masked
// in full, never cut short (internal/accountid; alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestRedactedKeyMasksWholeTokenAccountInFull(t *testing.T) {
	const key = "order:DU0000001"
	for _, account := range []string{"U123456789", "U1234567890123", "DU123456789012"} {
		body := key + " and " + account
		got := Redact(report.Alert{Key: key, Body: body}).Body
		if want := "[redacted] and [redacted]"; got != want {
			t.Errorf("%s: got %q, want %q", account, got, want)
		}
	}
}

// A key leaves the exact escape boundary intact. The folded check also
// sees the paper prefix starting at the last hex digit of the escape
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyKeepsEscapeBeforeAccount(t *testing.T) {
	const key = "order:DU0000001"
	for _, tc := range []struct{ body, exact, want string }{
		{`\x1DU0000003`, `\x1D[redacted]`, `\x1[redacted]`},
		{`\x1DF0000004`, `\x1D[redacted]`, `\x1[redacted]`},
		{`\u001DU0000003`, `\u001D[redacted]`, `\u001[redacted]`},
		{`\x1DUPLICATE`, `\x1DUPLICATE`, `\x1DUPLICATE`},
	} {
		checkExactPhonePasses(t, tc.body, tc.exact)
		plain := Redact(report.Alert{Key: "status:boost", Body: tc.body}).Body
		got := Redact(report.Alert{Key: key, Body: key + " " + tc.body}).Body
		if plain != tc.want || got != report.Redacted+" "+tc.want {
			t.Errorf("%s: got %q with the key redacted and %q without, want %q", tc.body, got, plain, tc.want)
		}
	}
}

// Each occurrence of a redacted key ends a word, as the redaction marker
// does, so an account glued to either side of it is still masked in full
// (internal/accountid; alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyBoundsAdjacentAccount(t *testing.T) {
	const key = "order:U0000001"
	for _, account := range []string{"U12345", "AB12345", "U1234567"} {
		for _, tc := range []struct{ body, want string }{
			{key + account, "[redacted][redacted]"},
			{account + key, "[redacted][redacted]"},
			{key + account + key, "[redacted][redacted][redacted]"},
		} {
			if got := Redact(report.Alert{Key: key, Body: tc.body}).Body; got != tc.want {
				t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
			}
		}
	}
}

// An account that sticks out past a redacted key occurrence is still read
// whole in the original text, so no fragment of it reaches the phone
// (internal/accountid; alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyInsideLongerAccount(t *testing.T) {
	for _, tc := range []struct{ key, body, want string }{
		{"DU76543", "see DU7654321 x", "see [redacted] x"},
		{"order:DU0000001x", "order:DU0000001xU12345", "[redacted]"},
		{"K-DU12345", "K-DU123456789", "[redacted]"},
		{"4567-DU55555", "DU1234567-DU55555", "[redacted]"},
		{"U1234567U1234567", "U1234567U1234567U123456789", "[redacted]"},
		{"56789U123456756789", "see AB123456789U123456756789U123456756789 now", "see [redacted] now"},
	} {
		if got := Redact(report.Alert{Key: tc.key, Body: tc.body}).Body; got != tc.want {
			t.Errorf("key %q, body %q: got %q, want %q", tc.key, tc.body, got, tc.want)
		}
	}
}

// Host and instance labels can contain digits without naming an IBKR
// account (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneKeepsDigitBearingHostAndInstance(t *testing.T) {
	clock := report.ClockDriftAlert("node1", report.ClockCheck{At: t0}, 2)
	if got := Redact(clock); got.AccountID != "node1" || got.Key != "clock-drift:node1" || got.Title != clock.Title {
		t.Errorf("want the host and clock key kept, got %q, %q, %q", got.AccountID, got.Key, got.Title)
	}
	instance := report.IncompleteReadUnreadableAlert("boost2", "unreadable", t0)
	if got := Redact(instance, "DU0000001"); got.AccountID != "boost2" || got.Key != instance.Key || got.Title != instance.Title {
		t.Errorf("want the instance and its key kept, got %q, %q, %q", got.AccountID, got.Key, got.Title)
	}
	// A dry-run alias with digits is not an IBKR account number, so it is not
	// matched inside other words: a host, an instance or a figure holding the
	// same digits stays readable.
	alias := report.IncompleteReadUnreadableAlert("boost2", "unreadable on host0007 after 10000007 ms", t0)
	got := Redact(alias, "0007")
	if got.AccountID != "boost2" || got.Key != alias.Key || got.Body != alias.Body || got.Title != alias.Title {
		t.Errorf("want text holding a digit-bearing alias kept, got %q, %q, %q", got.AccountID, got.Key, got.Body)
	}
}

// An alias inside a short account must not split the run beside a longer
// one (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneFoldedAliasPreservesAdjacentRun(t *testing.T) {
	got := Redact(report.Alert{Body: "U7654321x9U1234"}, "1234")
	if got.Body != "[redacted][redacted]" {
		t.Errorf("want both the account and the entire adjacent run masked, got %q", got.Body)
	}
}

// A key containing a short account can split the same run as an alias
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneFoldedKeyPreservesAdjacentRun(t *testing.T) {
	got := Redact(report.Alert{Key: "zU1234", Body: "U7654321x9zU1234"})
	if got.Body != "[redacted][redacted]" {
		t.Errorf("want both the account and the entire adjacent run masked, got %q", got.Body)
	}
}

// A configured ID that is not an IBKR account number (a dry-run alias of
// bare digits) is still masked where it stands as a whole word: only
// in-word matching is limited to account shapes (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksDigitAliasAsWholeWord(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"account 0000007 failed", "account [redacted] failed"},
		{"0000007", "[redacted]"},
		{"(0000007)", "([redacted])"},
		{"host-0000007 after 10000007 ms", "host-[redacted] after 10000007 ms"},
		{"x0000007y", "[redacted]y"},
		{"host0000007", "ho[redacted]"},
		{"10000007y", "10000007y"},
	} {
		a := report.Alert{Title: tc.text, Body: tc.text, PublicBody: tc.text}
		if got := Redact(a, "0000007"); got.Title != tc.want || got.Body != tc.want {
			t.Errorf("%q: want %q, got %q", tc.text, tc.want, got.Body)
		}
	}
	// The end of a parsed Go escape and each occurrence of a redacted key end
	// a word too, as for account numbers, so the alias written right beside
	// one is masked.
	for _, tc := range []struct{ key, body string }{
		{"status:boost", "0000007u1234"},
		{"status:boost", `bad\n0000007`},
		{"x:U1234567:x", "x:U1234567:x0000007"},
		{"x:U1234567:x", "0000007x:U1234567:x"},
	} {
		if got := Redact(report.Alert{Key: tc.key, Body: tc.body}, "0000007").Body; strings.Contains(got, "0000007") {
			t.Errorf("key %q, body %q: want the alias masked, got %q", tc.key, tc.body, got)
		}
	}
	// A span masked for a known account ends a word too, so the alias
	// written right against it is masked, whichever comes first.
	for _, body := range []string{"u12345670000007", "0000007u1234567", "X12345670000007"} {
		a := report.Alert{AccountID: "u1234567", Key: "status:boost", Body: body}
		if got := Redact(a, "0000007", "X1234567").Body; strings.ContainsAny(got, "0123456789") {
			t.Errorf("body %q: want every account and the alias masked, got %q", body, got)
		}
	}
}

// Non-ASCII text before a known account keeps every byte offset, so the
// account after it is masked whole in either case (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksKnownAccountAfterNonASCII(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"\u00e9t\u00e9 xU0000001y", "\u00e9t\u00e9 [redacted]y"},
		{"\u0130\u0130 xu0000001y", "\u0130\u0130 [redacted]y"},
		// strings.ToUpper turns each two-byte long s into a one-byte S, so
		// only an offset-keeping upper-casing masks the right bytes here.
		{"\u017f\u017f xu0000001y", "\u017f\u017f [redacted]y"},
	} {
		text, _ := strconv.Unquote(`"` + tc.text + `"`)
		want, _ := strconv.Unquote(`"` + tc.want + `"`)
		a := report.Alert{Title: text, Body: text, PublicBody: text}
		if got := Redact(a, "U0000001"); got.Body != want {
			t.Errorf("%q: want %q, got %q", text, want, got.Body)
		}
	}
}

// A longer digit run after DU or U is replaced whole, with nothing left over
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksWholeDigitRunAfterAccountPrefix(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"xDU0000000123y", "x[redacted]"},
		{"xU0000000123y", "[redacted]y"},
		{"xDU0000000123", "x[redacted]"},
	} {
		a := report.Alert{Title: tc.text, Body: tc.text, PublicBody: tc.text}
		if got := Redact(a); got.Title != tc.want || got.Body != tc.want {
			t.Errorf("%q: want %q, got %q", tc.text, tc.want, got.Body)
		}
	}
}

// A known number anywhere in a key hides the entire key, including
// occurrences in the text (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksEmbeddedAccountAndWholeKey(t *testing.T) {
	const account = "DU0000001"
	const key = "incident:prefix" + account + "suffix"
	const text = "x" + account + "y " + key + " U0000002"
	got := Redact(report.Alert{Key: key, AccountID: account, Title: text, Body: text, PublicBody: text})
	const want = "x[redacted] [redacted] [redacted]"
	if got.Key != report.Redacted || got.Title != want || got.Body != want || got.PublicBody != want {
		t.Errorf("embedded account or key not masked: %+v", got)
	}
}

// Repeated long prefixes must not exhaust the reporter deadline on a key
// that differs only at the last byte (ADR 0028).
func BenchmarkPhoneKeyNearMatch(b *testing.B) {
	block := "U1234" + strings.Repeat("a", 27)
	for _, size := range []int{1 << 18, 1 << 20, 1 << 22} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			body := strings.Repeat(block, size/len(block))
			a := report.Alert{Key: body[:size/2-1] + "b", Body: body}
			b.SetBytes(int64(size))
			for b.Loop() {
				Redact(a)
			}
		})
	}
}

// A malformed escape before a long run of DU with no digit is masked in
// linear time: a persistent record like it must not spend the reporter's
// service deadline rescanning shorter and shorter tails, and masking still
// fails closed on an account after it, masking that whole run (internal/accountid,
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksLongMalformedEscapeQuickly(t *testing.T) {
	long := `\q` + strings.Repeat("DU", 100000)
	done := make(chan report.Alert, 1)
	go func() {
		// The tail AB12345 is caught only by the malformed-escape fallback:
		// no other matcher reads it inside this word.
		done <- Redact(report.Alert{Body: "delivery " + long + " and " + `\q` + strings.Repeat("DU", 50000) + "xAB12345"})
	}()
	select {
	case got := <-done:
		want := "delivery " + long + " and " + `\` + report.Redacted
		if got.Body != want {
			t.Errorf("got %.80q…, want the digit-free run kept and the run holding AB12345 masked whole", got.Body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("masking a long malformed escape took more than 10s")
	}
}

// Each redacted key occurrence's edges are word boundaries independently of
// the other occurrences, so an account that starts inside one occurrence and
// ends at the next is read whole and merges with the first occurrence into one
// redaction, and a digit-bearing run between two occurrences stays readable
// only when no account between boundaries covers it (alerts-and-dashboard.md,
// "Account numbers on the phone"; internal/accountid).
func TestRedactedKeyReadsAccountBetweenOccurrences(t *testing.T) {
	for _, tc := range []struct{ key, body, want string }{
		{"order:AB12345", "order:AB123456789order:AB12345", "[redacted][redacted]"},
		{"order:AB12345", "see order:AB123456789order:AB12345 now", "see [redacted][redacted] now"},
		{"order:AB12345", "order:AB123456order:AB12345", "[redacted][redacted]"},
		{"order:AB12345", "order:AB1234567order:AB123456order:AB12345", "[redacted][redacted][redacted]"},
		{"order:AB12345", "order:AB12345x1order:AB12345", "[redacted]x1[redacted]"},
		{"order:AB12345", "order:AB1234567890order:AB12345", "[redacted]0[redacted]"},
		{"AB12345", "xAB12345678AB12345", "x[redacted][redacted]"},
		{"AB12345", "xAB12345U1234AB12345", "x[redacted][redacted][redacted]"},
		{"order:DU0000001", "order:DU000000123order:DU0000001", "[redacted]"},
		{"order:DU0000001", "order:DU0000001X12order:DU0000001", "[redacted]"},
	} {
		if got := Redact(report.Alert{Key: tc.key, Body: tc.body}).Body; got != tc.want {
			t.Errorf("key %q, body %q: got %q, want %q", tc.key, tc.body, got, tc.want)
		}
	}
}

// The account field Pushover appends is masked like the title and body, so a
// redacted key inside it is replaced too (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestRedactedKeyIsMaskedInTheAccountField(t *testing.T) {
	got := Redact(report.Alert{Key: "AB12345", AccountID: "nodeAB12345", Body: "AB12345"})
	if got.AccountID != "node"+report.Redacted {
		t.Errorf("account field %q, want the key masked: %q", got.AccountID, "node"+report.Redacted)
	}
}

// Masking one account inside a word can leave a shorter account standing as a
// whole token after the marker; an account-shaped word beside a redaction is
// masked too (internal/accountid, alerts-and-dashboard.md, "Account numbers
// on the phone").
func TestPhoneMasksAccountLeftWholeByAnInWordMatch(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"xU1234567U12345", "[redacted][redacted]"},
		{"see xU1234567U12345 now", "see [redacted][redacted] now"},
		{"xU1234567U12345\\nend", "[redacted][redacted]"},
	} {
		if got := Redact(report.Alert{Key: "status:boost", Body: tc.body}).Body; got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
		}
	}
}

// A live U inside a word is masked with the whole digit run after it, however
// long, so no digit of a longer run reaches the phone (ADR 0028;
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksWholeDigitRunAfterInWordLiveU(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"xU123456789", "[redacted]"},
		{"see xU1234567890 now", "see [redacted] now"},
	} {
		if got := Redact(report.Alert{Key: "status:boost", Body: tc.body}).Body; got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
		}
	}
	const digits = "123456789012"
	for n := 4; n <= len(digits); n++ {
		for _, lead := range []string{"", "x"} {
			for _, body := range []string{lead + "U" + digits[:n], "see " + lead + "U" + digits[:n] + " now"} {
				if got := Redact(report.Alert{Key: "status:boost", Body: body}).Body; strings.ContainsAny(got, "0123456789") {
					t.Errorf("%q: a digit reached the phone: %q", body, got)
				}
			}
		}
	}
}

// No digit reaches the phone when an account is split across two redacted key
// occurrences at any offset: starting inside one and running into the gap, or
// starting in the gap and ending inside the next, after any Go escape
// (alerts-and-dashboard.md, "Account numbers on the phone"; internal/accountid).
func TestRedactedKeySplitAccountsLeakNoDigit(t *testing.T) {
	keys := []string{"order:AB12345", "order:DU0000001", "AB12345", "DU12345", "U1234567", "x:U12345", "xU1234567", "U1234567:xAB12345"}
	accounts := []string{
		"AB123456789", "AB12345678", "AB123456", "DU0000003", "DUX12345", "DF1234567",
		"U1234567", "U12345678", "U123456789", "DU12345", "DU1AB12345", "ZU12345", "U1234567U12345",
		"AB12345678", "AB123456789",
	}
	escapes := []string{"", "see ", `\x1D`, `\x1`, `\u001D`, `\101`, `\n`, `\q`, "x"}
	checked := 0
	for _, key := range keys {
		for _, account := range accounts {
			// after: the gap follows an occurrence the account starts in;
			// before: the gap precedes an occurrence the account ends in.
			type split struct {
				gap           string
				after, before bool
			}
			splits := []split{{account, true, true}}
			for k := 1; k < len(account); k++ {
				if strings.HasSuffix(key, account[:k]) {
					splits = append(splits, split{account[k:], true, false})
				}
				if strings.HasPrefix(key, account[k:]) {
					splits = append(splits, split{account[:k], false, true})
				}
			}
			for _, sp := range splits {
				for _, escape := range escapes {
					bodies := []string{escape + key + sp.gap + key}
					if sp.after {
						bodies = append(bodies, key+sp.gap+key+sp.gap+key)
					}
					if sp.before {
						bodies = append(bodies, escape+sp.gap+key)
					}
					for _, body := range bodies {
						checked++
						got := Redact(report.Alert{Key: key, Body: body}).Body
						// The escape's own hex digits may stay; a key occurrence
						// can start inside it and take its last byte.
						kept := 0
						for kept < len(escape) && kept < len(got) && got[kept] == escape[kept] {
							kept++
						}
						if strings.ContainsAny(got[kept:], "0123456789") {
							t.Errorf("key %q, body %q: a digit reached the phone: %q", key, body, got)
						}
					}
				}
			}
		}
	}
	if checked < 1000 {
		t.Fatalf("checked only %d bodies", checked)
	}
}

// An account can start at any byte inside a redacted key occurrence, word
// edge or not, and run into the gap before the next occurrence; no digit of it
// reaches the phone (alerts-and-dashboard.md, "Account numbers on the phone";
// internal/accountid).
func TestRedactedKeyAccountStartingMidOccurrenceLeaksNoDigit(t *testing.T) {
	for _, tc := range []struct{ key, body, want string }{
		{"xU1234567", "xU123456789xU1234567", "[redacted][redacted]"},
		{"U1234567:xAB12345", "U1234567:xAB12345678U1234567:xAB12345", "[redacted][redacted]"},
	} {
		if got := Redact(report.Alert{Key: tc.key, Body: tc.body}).Body; got != tc.want {
			t.Errorf("key %q, body %q: got %q, want %q", tc.key, tc.body, got, tc.want)
		}
	}
	keys := []string{"xU1234567", "U1234567:xAB12345", "order:AB12345", "order:DU0000001", "AB12345", "x:U12345", "qDUX1234"}
	gaps := []string{"1", "9", "89", "789", "6789", "56789", "12", "123456", "A1", "X12"}
	checked := 0
	for _, key := range keys {
		for start := range key {
			for _, gap := range gaps {
				if !accountid.Is(key[start:] + gap) {
					continue
				}
				checked++
				body := key + gap + key
				if got := Redact(report.Alert{Key: key, Body: body}).Body; strings.ContainsAny(got, "0123456789") {
					t.Errorf("key %q, body %q (account from offset %d): a digit reached the phone: %q", key, body, start, got)
				}
			}
		}
	}
	if checked < 20 {
		t.Fatalf("checked only %d bodies", checked)
	}
}

// An account touching a key keeps its exact-case escape boundary before
// the folded check (alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyAfterEscapedAccountKeepsEscape(t *testing.T) {
	const key = "order:DU0000001"
	for _, tc := range []struct{ escaped, exact, want string }{
		{`\x1DU0000003`, `\x1D`, `\x1`},
		{`\x1DF0000004`, `\x1D`, `\x1`},
		{`\u001DU0000003`, `\u001D`, `\u001`},
		{`\U0000001DU0000003`, `\[redacted]D`, `\[redacted]`},
		{`\x1DFAB1234`, `\x1D`, `\x1`},
		{`\101DU0000003`, `\101`, `\101`},
		{`\nDU0000003`, `\n`, `\n`},
	} {
		checkExactPhonePasses(t, tc.escaped, tc.exact+report.Redacted)
		got := Redact(report.Alert{Key: key, Body: tc.escaped + key}).Body
		// The folded paper shape reaches into the letters of the key.
		if want := tc.want + report.Redacted; got != want {
			t.Errorf("%s: got %q, want %q", tc.escaped, got, want)
		}
		plain := Redact(report.Alert{Key: "status:boost", Body: tc.escaped}).Body
		if want := tc.want + report.Redacted; plain != want {
			t.Errorf("%s without the key: got %q, want %q", tc.escaped, plain, want)
		}
	}
}

// A malformed escape whose run holds an account-shaped tail is masked whole,
// so no shorter account is left standing beside the redaction however many
// account-shaped tails are chained in it (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksChainedTailsAfterMalformedEscapeWhole(t *testing.T) {
	got := Redact(report.Alert{Key: "status:boost", Body: `\U123456X12345Y12345`}).Body
	if want := `\` + report.Redacted; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A run beside a redaction can end in an account even after a valid or
// malformed escape (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountLeftBeforeAnInWordMatch(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"see U12345DU1234567x now", "see [redacted][redacted] now"},
		{"bad\\nU12345DU1234567", "[redacted][redacted]"},
		{"bad\\nAB12345U1234567x", "[redacted][redacted]x"},
		{"bad\\xU3559U1234567x", "[redacted][redacted]x"},
	} {
		if got := Redact(report.Alert{Key: "status:boost", Body: tc.body}).Body; got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
		}
	}
}

// A configured account written in lower case is still an IBKR account
// number, so it is masked inside words and as a whole token: the shape
// check reads it upper-cased (alerts-and-dashboard.md, "Account numbers on
// the phone").
func TestPhoneMasksLowerCaseConfiguredAccount(t *testing.T) {
	a := report.IncompleteReadUnreadableAlert("boost2", "unreadable for u0000001 and xu0000001y", t0)
	got := Redact(a, "u0000001")
	for _, field := range []string{got.Title, got.Body} {
		if strings.Contains(field, "u0000001") {
			t.Errorf("want the lower-case account masked, got %q", field)
		}
	}
}

// A known account quoted in the other case in the text is masked too: the
// text is matched ignoring ASCII case (fail closed, alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksKnownAccountQuotedInOtherCase(t *testing.T) {
	a := report.Alert{
		Key:   "status:u0000001",
		Title: "unreadable u0000001",
		Body:  "for u0000001 and xu0000001y",
	}
	got := Redact(a, "U0000001")
	for _, field := range []string{got.Key, got.Title, got.Body} {
		if strings.Contains(strings.ToUpper(field), "U0000001") {
			t.Errorf("want the account masked whatever its case, got %q", field)
		}
	}
}

// The alert's own account field is read upper-cased too, so a lower-case
// account is masked when the journal was not read on this run or names
// another account (fail closed, alerts-and-dashboard.md, "Account numbers on
// the phone").
func TestPhoneMasksLowerCaseAlertAccount(t *testing.T) {
	for name, configured := range map[string][]string{
		"no configured account":      nil,
		"another configured account": {"U0000009"},
	} {
		t.Run(name, func(t *testing.T) {
			a := report.IncompleteReadUnreadableAlert("u0000001", "unreadable for u0000001 and xu0000001y", t0)
			got := Redact(a, configured...)
			for _, field := range []string{got.AccountID, got.Key, got.Title, got.Body} {
				if strings.Contains(field, "u0000001") {
					t.Errorf("want the lower-case account masked, got %q", field)
				}
			}
		})
	}
}

// The literal matcher reports every occurrence, overlapping ones included, so
// a self-overlapping account is masked whole (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestMatchAccountLiteralFindsOverlappingOccurrences(t *testing.T) {
	var got [][2]int
	matchAccountLiteral("121212121", "1212121", func(start, end int) {
		got = append(got, [2]int{start, end})
	})
	want := [][2]int{{0, 7}, {2, 9}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("want %v, got %v", want, got)
	}
}

// Only strictly overlapping occurrences of a redacted key merge into one
// redaction: an occurrence that only touches an overlapping pair is its own
// redaction, so the word beside it stays readable, and no account digit
// reaches the phone (alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyAdjacentOccurrenceBesideOverlapStaysSeparate(t *testing.T) {
	const key = "x:U1234567:x"
	for _, tc := range []struct{ body, want string }{
		{"keepx:U1234567:xx:U1234567:x:U1234567:x", "keep[redacted][redacted]"},
		{"x:U1234567:x:U1234567:xx:U1234567:xkeep", "[redacted][redacted]keep"},
		{"see keepx:U1234567:xx:U1234567:x:U1234567:x now", "see keep[redacted][redacted] now"},
		{"x:U1234567:x:U1234567:xx:U1234567:xx:U1234567:x:U1234567:x", "[redacted][redacted][redacted]"},
		// The overlapping pair's redaction still takes the letters and digits
		// touching either end when no touching copy shields them.
		{"keepx:U1234567:x:U1234567:x", "[redacted]"},
		{"x:U1234567:x:U1234567:xkeep", "[redacted]"},
		{"k9x:U1234567:x:U1234567:xk9", "[redacted]"},
		{"k9x:U1234567:xx:U1234567:x:U1234567:xk9", "k9[redacted][redacted]"},
	} {
		got := Redact(report.Alert{Key: key, Body: tc.body}).Body
		if got != tc.want {
			t.Errorf("body %q: got %q, want %q", tc.body, got, tc.want)
		}
		// The key's account digits are 1 to 7; the 9 in "k9" is ordinary text.
		if strings.ContainsAny(got, "1234567") {
			t.Errorf("body %q: an account digit reached the phone: %q", tc.body, got)
		}
	}
}

// A nine-digit live account after another live number in the same word
// leaves no digit behind, whether configured or not (ADR 0028,
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksNineDigitAccountInsideWord(t *testing.T) {
	const configured = "U123456789"
	const delivery = "U1234567U123456789"
	for _, accounts := range [][]string{{configured}, nil} {
		got := Redact(report.Alert{Key: "delivery:node1", Body: "Waiting for " + delivery}, accounts...).Body
		if strings.ContainsAny(got, "0123456789") {
			t.Errorf("configured %q: a digit reached the phone: %q", accounts, got)
		}
	}
}
