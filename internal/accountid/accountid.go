// Package accountid finds IBKR account numbers in text, the one pattern the
// replay's report (internal/shadow), the alerts, summary and public issues
// (internal/report) and, as its Python twin adapter/ibkr/masking.py, the
// adapter mask by: no account number leaves the server unmasked
// (docs/live-trading/lessons-2026-10.md L12).
package accountid

import "regexp"

// token is a run of ASCII letters and digits: only those make a longer word,
// so a number between underscores or punctuation is still a number.
var token = regexp.MustCompile(`[A-Za-z0-9]+`)

// number is the shape of a whole token that is an IBKR account number: one
// or two capitals and five to nine digits (U1234567, DU1234567); DU or DF (a
// paper or paper advisor account) and five or more capitals and digits
// (DUX1234567); or U or DU and four or more digits
// (docs/live-trading/lessons-2026-10.md L12, docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"). Is adds that the token holds a digit.
var number = regexp.MustCompile(`^(?:[A-Z]{1,2}\d{5,9}|D[UF][0-9A-Z]{5,}|D?U\d{4,})$`)

// digit finds a digit in a token.
var digit = regexp.MustCompile(`\d`)

// Is reports whether t, a whole token, is an IBKR account number: shaped
// like one and holding a digit, since every IBKR account number has digits
// and a word of capitals alone (DURATION, DUPLICATE) is not one (see number).
// RE2 has no lookahead, so the digit is a second check; the Python twin
// reads the same rule as one pattern with a lookahead.
func Is(t string) bool { return number.MatchString(t) && digit.MatchString(t) }

// Index returns the start and end offsets in s of every IBKR account number,
// in order, using the same whole-token rule as Replace (see Is).
func Index(s string) [][]int {
	var found [][]int
	for at := 0; at < len(s); {
		loc := token.FindStringIndex(s[at:])
		if loc == nil {
			break
		}
		start, end := at+loc[0], at+loc[1]
		if Is(s[start:end]) {
			found = append(found, []int{start, end})
		}
		at = end
	}
	return found
}

// Replace returns s with every IBKR account number replaced by repl of it;
// each caller keeps its own replacement text.
func Replace(s string, repl func(id string) string) string {
	return token.ReplaceAllStringFunc(s, func(t string) string {
		if !Is(t) {
			return t
		}
		return repl(t)
	})
}

// FirstSuffix returns the first position i at or after from for which
// Is(s[i:]) holds, or -1 if there is none. It reads s once from the end and
// then judges each suffix in constant time, so a long run such as DUDUDU…
// with no digit costs linear time, where calling Is on every suffix would
// cost quadratic time (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"). It accepts exactly the suffixes Is
// accepts, the shapes of number above.
func FirstSuffix(s string, from int) int {
	n := len(s)
	if from < 0 {
		from = 0
	}
	// upperOrDigit[i]: s[i:] is only capitals and digits; digits[i]: s[i:]
	// is only digits; hasDigit[i]: s[i:] holds a digit.
	upperOrDigit := make([]bool, n+1)
	digits := make([]bool, n+1)
	hasDigit := make([]bool, n+1)
	upperOrDigit[n], digits[n] = true, true
	for i := n - 1; i >= 0; i-- {
		d, u := isDigit(s[i]), isUpper(s[i])
		upperOrDigit[i] = upperOrDigit[i+1] && (d || u)
		digits[i] = digits[i+1] && d
		hasDigit[i] = hasDigit[i+1] || d
	}
	for i := from; i < n; i++ {
		m := n - i
		// One or two capitals and five to nine digits.
		for k := 1; k <= 2 && k < m; k++ {
			if isUpper(s[i+k-1]) && (k == 1 || isUpper(s[i])) && m-k >= 5 && m-k <= 9 && digits[i+k] {
				return i
			}
		}
		// DU or DF and five or more capitals and digits, holding a digit.
		if m >= 7 && s[i] == 'D' && (s[i+1] == 'U' || s[i+1] == 'F') && upperOrDigit[i+2] && hasDigit[i+2] {
			return i
		}
		// U or DU and four or more digits.
		if m >= 5 && s[i] == 'U' && digits[i+1] {
			return i
		}
		if m >= 6 && s[i] == 'D' && s[i+1] == 'U' && digits[i+2] {
			return i
		}
	}
	return -1
}

// Bounded reports account numbers whose two ends are both boundaries, where
// boundary, one entry per offset 0 to len(s), marks the offsets the caller
// treats as word edges, such as where a redacted key starts or ends
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone"). For
// each boundary end it calls record once with the longest such span ending
// there, which holds every shorter one, so the spans' union is the union of
// every account between two boundaries. It reads s once and judges each end
// in constant time, so it is linear however many boundaries there are. It
// accepts exactly the spans Is accepts, the shapes of number above.
func Bounded(s string, boundary []bool, record func(start, end int)) {
	n := len(s)
	// digitsFrom[e] and capsOrDigitsFrom[e]: where the run of digits, and of
	// capitals and digits, ending at e starts; lastDigit[e]: the last digit
	// before e, or -1; paperAt[i]: the first boundary at or after i where
	// DU or DF starts, or n.
	digitsFrom := make([]int, n+1)
	capsOrDigitsFrom := make([]int, n+1)
	lastDigit := make([]int, n+1)
	lastDigit[0] = -1
	for e := 1; e <= n; e++ {
		c := s[e-1]
		digitsFrom[e], capsOrDigitsFrom[e], lastDigit[e] = e, e, lastDigit[e-1]
		if isDigit(c) {
			digitsFrom[e], lastDigit[e] = digitsFrom[e-1], e-1
		}
		if isDigit(c) || isUpper(c) {
			capsOrDigitsFrom[e] = capsOrDigitsFrom[e-1]
		}
	}
	paperAt := make([]int, n+1)
	paperAt[n] = n
	for i := n - 1; i >= 0; i-- {
		paperAt[i] = paperAt[i+1]
		if boundary[i] && i+1 < n && s[i] == 'D' && (s[i+1] == 'U' || s[i+1] == 'F') {
			paperAt[i] = i
		}
	}
	for e := 1; e <= n; e++ {
		if !boundary[e] {
			continue
		}
		start := e
		take := func(i int) {
			if i >= 0 && boundary[i] {
				start = min(start, i)
			}
		}
		d := digitsFrom[e]
		// One or two capitals and five to nine digits.
		for m := 5; m <= 9 && e-m >= d; m++ {
			if i := e - m - 1; i >= 0 && isUpper(s[i]) {
				take(i)
				if i > 0 && isUpper(s[i-1]) {
					take(i - 1)
				}
			}
		}
		// U or DU and four or more digits.
		if e-d >= 4 && d > 0 && s[d-1] == 'U' {
			take(d - 1)
			if d > 1 && s[d-2] == 'D' {
				take(d - 2)
			}
		}
		// DU or DF and five or more capitals and digits, holding a digit.
		if i := paperAt[capsOrDigitsFrom[e]]; i+7 <= e && lastDigit[e] >= i+2 {
			take(i)
		}
		if start < e {
			record(start, e)
		}
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }
