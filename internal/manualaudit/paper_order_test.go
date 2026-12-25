package manualaudit

import (
	"strings"
	"testing"
)

// The relay retires an expired release itself, and its notice is acted on
// only after the IBKR check by orderRef, never by a fresh run on the notice
// alone (docs/manual/order-lifecycle.md). A refusal, a stopped
// hand-over and a Boost clearance each require different evidence
// (ADR 0026, "The adapter" and "Boost", adapter/ibkr/relay.py).
func TestFirstPaperOrderRecovery(t *testing.T) {
	text := strings.Join(strings.Fields(readRepoFile(t, "docs/runbooks/first-paper-order.md")), " ")
	for _, stale := range []string{"refused as stale", "Boost reads no operator clearance", "**No command or fresh run is needed.**"} {
		if strings.Contains(text, stale) {
			t.Errorf("first-paper-order.md still says %q", stale)
		}
	}
	for _, tc := range []struct {
		start, end string
		want       []string
	}{
		{"### D1.", "#### A persistent refusal", []string{
			"the relay retires it automatically", "retired (session over)", "execution.order.retired",
			"check IBKR open orders and executions by `orderRef`", "**Never approve a fresh run on this notice alone**",
			"If IBKR shows nothing under that `orderRef`, no command or fresh run is needed, and do not use `resolve`, `retire` or a clearance for this notice",
			"If IBKR shows an order under that `orderRef`, the retirement was wrong: go to [D2](#d2-the-program-stopped-while-sending)",
			"If the order may have reached IBKR, go straight to [D2]",
		}},
		{"#### A persistent refusal", "#### Boost clearance", []string{
			"hard-limit refusal", "even after the session ends", "both match the recorded refusal", "no hand-over mark",
			"`unsendable` is `true`", "relay.py retire", "refuses `--never-sent` here",
			"`unsendable` is `false`", "resolve PENDING_FILE CLIENT_ORDER_ID --never-sent", "tells the engine nothing",
		}},
		{"#### Boost clearance", "### D2.", []string{
			"operator.rebalance.cleared", "still undecided", "no venue order ID", "neither accepted nor rejected",
			"stays released", "still counts as being sold", "buy is not planned again",
			"Only clear an order you know was never sent", "Never clear a retirement",
		}},
		{"### D2.", "### D3.", []string{
			"Check IBKR's open orders and executions first", "Never use `--never-sent` or `retire`",
			"Do not clear a Boost order", "stop for a person", "PENDING_FILE.not-handed-over",
			"never claim the order was never sent", "Never resend",
		}},
	} {
		_, rest, found := strings.Cut(text, tc.start)
		section, _, ended := strings.Cut(rest, tc.end)
		if !found || !ended {
			t.Errorf("first-paper-order.md lacks recovery between %q and %q", tc.start, tc.end)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(section, want) {
				t.Errorf("%s lacks %q", tc.start, want)
			}
		}
	}
}

// Every manual chapter that explains the Boost retirement notice sends the
// operator to IBKR by orderRef before any action and never reads the notice
// as proof that nothing reached IBKR (docs/manual/order-lifecycle.md; ADR
// 0026, "Boost"). The four order chapters also say never to approve a fresh
// run on the notice alone; the alerts chapter carries the IBKR check.
func TestRetirementNoticeChaptersKeepTheIBKRCheck(t *testing.T) {
	const ibkrCheck = "open orders and executions by orderref"
	const noFreshRun = "never approve a fresh run"
	for _, tc := range []struct {
		file string
		want []string
	}{
		{"docs/manual/paper-trading.md", []string{ibkrCheck, noFreshRun}},
		{"docs/manual/ibkr-adapter.md", []string{ibkrCheck, noFreshRun}},
		{"docs/manual/boost.md", []string{ibkrCheck, noFreshRun}},
		{"docs/manual/order-lifecycle.md", []string{ibkrCheck, noFreshRun}},
		{"docs/manual/alerts-and-dashboard.md", []string{ibkrCheck}},
	} {
		text := strings.ToLower(strings.Join(strings.Fields(readRepoFile(t, tc.file)), " "))
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", tc.file, want)
			}
		}
		for _, stale := range []string{
			"nothing for the order", "unless the notice says",
			"| nothing ([order lifecycle]", "nothing for `session over`",
		} {
			if strings.Contains(text, stale) {
				t.Errorf("%s still says %q", tc.file, stale)
			}
		}
	}
}
