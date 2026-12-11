package shadow

import (
	"regexp"
)

// The replay reads production logs, which name the broker accounts, and
// its report is read and pasted off the server, so every line it writes
// is masked: real account IDs never leave the server unmasked
// (docs/live-trading/lessons-2026-10.md, L12;
// docs/manual/shadow-replay.md, "What it never prints").

// accountField is a JSON account_id field and its value.
var accountField = regexp.MustCompile(`("account_id"\s*:\s*)"[^"]*"`)

// token is a run of letters and digits: only those make a longer word, so
// an ID between underscores or punctuation is still an ID (docs/live-trading/lessons-2026-10.md, L12).
var token = regexp.MustCompile(`[A-Za-z0-9]+`)

// brokerAccount is a whole token that is an IBKR account ID: a paper
// account (DU…), a paper advisor account (DF…) or a live account (U and
// digits).
var brokerAccount = regexp.MustCompile(`^(?:D[UF][0-9A-Z]{5,}|U\d{5,})$`)

// Mask replaces every IBKR account ID in s with a mask keeping its last two
// characters, so two accounts can still be told apart, and every JSON
// account_id value with "<account>".
func Mask(s string) string {
	s = accountField.ReplaceAllString(s, `$1"<account>"`)
	return token.ReplaceAllStringFunc(s, func(t string) string {
		if !brokerAccount.MatchString(t) {
			return t
		}
		return "<account …" + t[len(t)-2:] + ">"
	})
}
