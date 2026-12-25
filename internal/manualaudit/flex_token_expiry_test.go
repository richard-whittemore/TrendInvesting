package manualaudit

import (
	"strings"
	"testing"
)

func TestFlexTokenRenewalSources(t *testing.T) {
	const heading = "Deposits and withdrawals, read from IBKR"
	_, expiry, ok := strings.Cut(manualSection(t, "reconciliation.md", heading), "### Flex token expiry")
	if !ok {
		t.Fatal("missing Flex renewal instructions")
	}
	requireIn(t, expiry, heading, `TI_FLEX_EXPIRY_BOOST=[^|]+\|[^|]*secrets\.env[^|]*accounts/boost\.env`, "both Boost token sources")
	requireIn(t, expiry, heading, `TI_FLEX_EXPIRY_TRAD_IRA=[^|]+\|[^|]*accounts/trad-ira\.env`, "the Traditional IRA token source")
}

func TestFlexTokenAlertIndex(t *testing.T) {
	const heading = "Which chapter explains each alert"
	index := manualSection(t, "alerts-and-dashboard.md", heading)
	for title, urgency := range map[string]string{
		"Flex token expiry date <problem>":          "routine",
		"Flex token <expires or expired> on <date>": "routine[^|]*urgent",
	} {
		requireIn(t, index, heading, "<account>: "+title+`[^|]*\|[^|]*`+urgency+`[^|]*\|[^|]*\(reconciliation\.md#flex-token-expiry\)`, title+" with urgency and renewal link")
	}
}
