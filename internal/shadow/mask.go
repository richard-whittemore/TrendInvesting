package shadow

import (
	"regexp"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
)

// The replay reads production logs, which name the broker accounts, and
// its report is read and pasted off the server, so every line it writes
// is masked: real account IDs never leave the server unmasked
// (docs/live-trading/lessons-2026-10.md, L12;
// docs/manual/shadow-replay.md, "What it never prints").

// accountField is a JSON account_id field and its value.
var accountField = regexp.MustCompile(`("account_id"\s*:\s*)"[^"]*"`)

// Mask replaces every IBKR account ID in s, as internal/accountid finds them,
// with a mask keeping its last two characters, so two accounts can still be
// told apart, and every JSON account_id value with "<account>".
func Mask(s string) string {
	s = accountField.ReplaceAllString(s, `$1"<account>"`)
	return accountid.Replace(s, func(id string) string {
		return "<account …" + id[len(id)-2:] + ">"
	})
}
