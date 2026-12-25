package report

import (
	"fmt"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

const KindFlexExpiry Kind = "flex-token-expiry"

// FlexExpirySetting names the non-secret date in reporter.env for a
// deployment instance (docs/manual/reconciliation.md, "Flex token expiry").
func FlexExpirySetting(instance string) string {
	return "TI_FLEX_EXPIRY_" + strings.ToUpper(strings.ReplaceAll(instance, "-", "_"))
}

// FlexTokenExpiryAlert checks the expiry date shown in Client Portal
// (docs/manual/reconciliation.md, "Flex token expiry"). The date and
// severity identify separate deliveries so a warning cannot mask a page.
// Open alert keys keep a clock correction from lowering the stage for
// the same date. An invalid date warrants a notice but resolves nothing.
func FlexTokenExpiryAlert(instance, date string, now time.Time, open map[string]bool) (alert Alert, due, valid bool) {
	prefix := string(KindFlexExpiry) + ":" + instance + ":"
	expiry, err := time.ParseInLocation(time.DateOnly, date, nysecalendar.NewYork)
	if err != nil || expiry.Year() == 0 {
		key, problem := "invalid", "is invalid"
		if date == "" {
			key, problem = "missing", "is not recorded"
		}
		return Alert{
			Key: prefix + key, Kind: KindFlexExpiry, Severity: Routine, AccountID: instance, At: now,
			Title: fmt.Sprintf("%s: Flex token expiry date %s", instance, problem),
			Body:  fmt.Sprintf("Set %s in reporter.env to the Flex Web Service expiry for this paper login. Use a valid YYYY-MM-DD date. Never enter the token there.", FlexExpirySetting(instance)),
		}, true, false
	}

	local := now.In(nysecalendar.NewYork)
	key := func(stage Severity) string { return prefix + string(stage) + ":" + date }
	severity := Routine
	if open[key(Urgent)] || !expiry.After(local.AddDate(0, 0, 7)) {
		severity = Urgent
	} else if !open[key(Routine)] && expiry.After(local.AddDate(0, 0, 30)) {
		return Alert{}, false, true
	}
	verb := "expires"
	if !local.Before(expiry.AddDate(0, 0, 1)) {
		verb = "expired"
	}
	return Alert{
		Key: key(severity), Kind: KindFlexExpiry, Severity: severity,
		AccountID: instance, At: now, Repeat: severity == Routine,
		Title: fmt.Sprintf("%s: Flex token %s on %s", instance, verb, date),
		Body:  "Generate a new token with this account's paper login and update the expiry date in reporter.env. See docs/manual/reconciliation.md, \"Flex token expiry\".",
	}, true, true
}
