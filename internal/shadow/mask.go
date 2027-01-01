package shadow

import (
	"regexp"
	"strconv"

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
func MaskService(s string) string {
	return phonemask.ReplaceInWords(Mask(s), maskID)
}

func maskID(id string) string {
	return "<account …" + id[len(id)-2:] + ">"
}
