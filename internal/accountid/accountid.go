// Package accountid finds IBKR account numbers in text, the one pattern the
// replay's report (internal/shadow), the alerts, summary and public issues
// (internal/report) and, as its Python twin adapter/ibkr/masking.py, the
// adapter mask by: no account number leaves the server unmasked
// (docs/live-trading/lessons-2026-10.md L12; ADR 0028).
package accountid

import "regexp"

// token is a run of ASCII letters and digits: only those make a longer word,
// so a number between underscores or punctuation is still a number.
var token = regexp.MustCompile(`[A-Za-z0-9]+`)

// number is the shape of a whole token that is an IBKR account number: one
// or two capitals and five to nine digits (U1234567, DU1234567); DU or DF (a
// paper or paper advisor account) and five or more capitals and digits
// (DUX1234567); or U or DU and four or more digits
// (docs/live-trading/lessons-2026-10.md L12; ADR 0028). Is adds that the token
// holds a digit.
var number = regexp.MustCompile(`^(?:[A-Z]{1,2}\d{5,9}|D[UF][0-9A-Z]{5,}|D?U\d{4,})$`)

// digit finds a digit in a token.
var digit = regexp.MustCompile(`\d`)

// Is reports whether t, a whole token, is an IBKR account number: shaped
// like one and holding a digit, since every IBKR account number has digits
// and a word of capitals alone (DURATION, DUPLICATE) is not one (ADR 0028).
// RE2 has no lookahead, so the digit is a second check; the Python twin
// reads the same rule as one pattern with a lookahead.
func Is(t string) bool { return number.MatchString(t) && digit.MatchString(t) }

// Index returns the start and end offsets in s of every IBKR account number,
// each a whole token, in order; the numbers Replace replaces (ADR 0028).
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
