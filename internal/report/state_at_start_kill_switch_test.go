package report_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestTheStartupKillSwitchLineOffersTheSaleOnlyInTheMarginAccount: an
// engaged kill switch refuses every order except ADR 0019's one sale back to
// 98% in a margin account (ADR 0026, point 3 and the limits table), so the
// standing told at reporter start names that exception for Boost's account
// alone; a momentum account, in a cash IRA, is told every order is refused.
func TestTheStartupKillSwitchLineOffersTheSaleOnlyInTheMarginAccount(t *testing.T) {
	momentum := &stream{t: t, account: "ira-traditional"}
	momentum.add(event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", day(0).Add(-time.Hour), momentumConfiguration())
	momentum.add(event.KillSwitchEventType, event.KillSwitchSchemaVersion, "kill-switch:1", day(1),
		event.KillSwitchPayload{AccountID: "ira-traditional", AsOf: day(1), Engaged: true, Operator: "owner", Detail: "by hand"})
	a, ok, err := report.StateAtStartAlert(momentum.out, nil)
	if err != nil || !ok {
		t.Fatalf("an engaged kill switch must page: %+v, %v, %v", a, ok, err)
	}
	for _, text := range []string{a.Body, a.PublicBody} {
		if !strings.Contains(text, "kill switch is engaged") || !strings.Contains(text, "every order is refused") {
			t.Errorf("the momentum account's kill switch is not named as refusing every order:\n%s", text)
		}
		if strings.Contains(text, "98%") {
			t.Errorf("the momentum account is offered the margin account's sale back to 98%%:\n%s", text)
		}
	}

	boost := newStream(t)
	boost.add(event.KillSwitchEventType, event.KillSwitchSchemaVersion, "kill-switch:1", day(1),
		event.KillSwitchPayload{AccountID: "joint", AsOf: day(1), Engaged: true, Operator: "owner", Detail: "by hand"})
	b, ok := stateAtStart(t, boost)
	if !ok {
		t.Fatalf("an engaged kill switch must page: %+v", b)
	}
	for _, text := range []string{b.Body, b.PublicBody} {
		if !strings.Contains(text, "every order is refused but the one sale back to 98%") {
			t.Errorf("Boost's kill switch line lost the margin account's sale back to 98%%:\n%s", text)
		}
	}
}
