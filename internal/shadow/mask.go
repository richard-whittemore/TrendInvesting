package shadow

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
	"github.com/richard-whittemore/TrendInvesting/internal/phonemask"
)

// The replay reads production logs, which name the broker accounts, and
// its report is read and pasted off the server, so every line it writes
// is masked: real account IDs never leave the server unmasked
// (docs/live-trading/lessons-2026-10.md, L12;
// docs/manual/shadow-replay.md, "What it never prints").

// accountField is a JSON account_id field and its value.
var accountField = regexp.MustCompile(`("account_id"\s*:\s*)"[^"]*"`)

// escapedToken is a backslash and the run of letters and digits after it, so
// an escape already written into a reason (\n, \t, \x41, \u0041) can be told
// from an account number right after it.
var escapedToken = regexp.MustCompile(`\\[A-Za-z0-9]+`)

// Mask replaces every IBKR account ID in s, as internal/accountid finds them,
// with a mask keeping its last two characters, so two accounts can still be
// told apart, and every JSON account_id value with "<account>". An account
// number directly after a backslash escape is masked too: a reason a handler
// quoted with %q holds `\nDU1234567`, which accountid reads as the one word
// nDU1234567 (docs/manual/shadow-replay.md, "What it never prints").
func Mask(s string) string {
	s = accountField.ReplaceAllString(s, `$1"<account>"`)
	s = accountid.Replace(s, maskID)
	return escapedToken.ReplaceAllStringFunc(s, func(token string) string {
		if _, _, tail, err := strconv.UnquoteChar(token, 0); err == nil {
			if accountid.Is(tail) {
				return token[:len(token)-len(tail)] + maskID(tail)
			}
			return token
		}
		// An escape strconv cannot parse fails closed: the whole run after
		// the backslash is masked when any account-shaped tail is in it.
		if accountid.FirstSuffix(token, 2) < 0 {
			return token
		}
		return `\` + maskID(token)
	})
}

// MaskService extends Mask to account numbers embedded in paths, errors
// and operator receipts (docs/manual/operator.md, "Checking the switch").
// Inside a longer word it masks only a DU or DF run and a U with seven or
// more digits (phonemask.IndexInWords). It reads s as written, then reads
// what is left on an ASCII-upper-cased copy at the same byte offsets, so a
// number in lower case is masked too (fail closed); each span is masked in
// the original, and every escape is parsed from the original, since
// upper-casing \n would make it no escape. A span found as written is never
// widened by the upper-cased read.
func MaskService(s string) string {
	s = accountField.ReplaceAllString(s, `$1"<account>"`)
	// seen is s with each masked span blanked by a byte that is no letter or
	// digit, so no later pass reads into it.
	seen := []byte(s)
	ends := make([]int, len(s))
	mask := func(start, end int) {
		ends[start] = end
		for i := start; i < end; i++ {
			seen[i] = 0
		}
	}
	read := func() {
		for _, loc := range accountid.Index(string(seen)) {
			mask(loc[0], loc[1])
		}
		for _, loc := range escapedToken.FindAllIndex(seen, -1) {
			token, shape := s[loc[0]:loc[1]], string(seen[loc[0]:loc[1]])
			if _, _, tail, err := strconv.UnquoteChar(token, 0); err == nil {
				if cut := len(token) - len(tail); accountid.Is(shape[cut:]) {
					mask(loc[0]+cut, loc[1])
				}
				continue
			}
			// An escape strconv cannot parse fails closed, as in Mask.
			if accountid.FirstSuffix(shape, 2) >= 0 {
				mask(loc[0]+1, loc[1])
			}
		}
		for _, loc := range phonemask.IndexInWords(string(seen)) {
			mask(loc[0], loc[1])
		}
	}
	read()
	seen = []byte(upperASCII(string(seen)))
	read()
	var out strings.Builder
	last := 0
	for start, end := range ends {
		if end > 0 {
			out.WriteString(s[last:start])
			out.WriteString(maskID(s[start:end]))
			last = end
		}
	}
	out.WriteString(s[last:])
	return out.String()
}

// upperASCII upper-cases ASCII letters only, so the result has the same
// length and byte offsets as s; strings.ToUpper can change the length of
// non-ASCII text (docs/manual/operator.md, "Checking the switch").
func upperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'a' <= c && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

func maskID(id string) string {
	return "<account …" + id[len(id)-2:] + ">"
}
