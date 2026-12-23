package manualaudit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/gatewayheal"
)

// The link-only notice's remedy lives in one place, the server manual's
// "Gateway healer" section; the other chapters point to it and never repeat
// advice that has gone stale (docs/manual/server.md, "Gateway healer").
func TestGatewayUnreachableNoticeManualRemedy(t *testing.T) {
	read := func(file string) string {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", file))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(raw)), " ")
	}
	server := read("server.md")
	if !strings.Contains(server, "## The Gateway is logged out") {
		t.Fatal("server.md lacks the heading targeted by the Gateway healer link")
	}
	_, overview, ok := strings.Cut(read("alerts-and-dashboard.md"), "The link-only notice reports")
	if !ok {
		t.Fatal("alerts-and-dashboard.md lacks the link-only notice overview")
	}
	overview, _, ok = strings.Cut(overview, "An IBC logout or refused login")
	if !ok {
		t.Fatal("alerts-and-dashboard.md lacks the end of the link-only notice overview")
	}
	// The healer comes first, and outside a window the notice fails closed:
	// no restart by hand, stop for the developer (server.md, "The Gateway is
	// logged out").
	for _, want := range []string{"If its newest row for this outage is", "Otherwise, inside a scheduled IBKR window, wait for the Gateway healer.", "do not restart the Gateway or start the affected adapters by hand", "tell the developer", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "[The Gateway is logged out](server.md#the-gateway-is-logged-out), its \"Gateway healer\" part"} {
		if !strings.Contains(overview, want) {
			t.Errorf("alerts-and-dashboard.md lacks conditional overview remedy %q", want)
		}
	}
	// The command is the Gateway unit the healer restarts (gatewayheal.GatewayUnit).
	restart := "sudo systemctl restart " + strings.TrimSuffix(gatewayheal.GatewayUnit, ".service")
	const logout = "The Gateway is logged out"
	section := manualSection(t, "server.md", logout)
	for _, want := range []string{"Inside a scheduled IBKR window", "If its newest row for this outage is", "**Do not restart the Gateway by hand for this notice**", "do not start or restart the affected adapters either", "stop and tell the developer", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "only when an adapter stops at the end of a scheduled window"} {
		requireIn(t, section, logout, regexp.QuoteMeta(want), "the link-only remedy "+want)
	}
	// No hand-restart procedure for the IBKR-unreachable notice: the reviews
	// found no hand check that excludes a queued healer start, an earlier
	// adapter start in the outage or a lost hand-over record, so the notice
	// stops for a person (server.md, "The Gateway is logged out").
	_, unreachable, _ := strings.Cut(section, "For the IBKR-unreachable notice")
	unreachable, _, _ = strings.Cut(unreachable, "Only matching login, reset-wait")
	for _, file := range []string{"server.md", "alerts-and-dashboard.md"} {
		for _, procedure := range []string{"veto it with", "healer finished or vetoed", "restart by hand only after", "restart only after, in order"} {
			if strings.Contains(read(file), procedure) {
				t.Errorf("%s still has a hand restart for the IBKR-unreachable notice (%q)", file, procedure)
			}
		}
	}
	for _, procedure := range []string{restart, "systemctl is-active", "hand-over check"} {
		if strings.Contains(unreachable, procedure) {
			t.Errorf("server.md's IBKR-unreachable remedy still gives a hand restart (%q)", procedure)
		}
	}
	// A healer that stood down for a login problem, an order mid-hand-over, a
	// hand-over it could not check or the owner's veto must not be overridden by a hand restart. The check below proves
	// only that each reason is still a string in the healer's source
	// (internal/gatewayheal/heal.go), not that the healer says it on every path.
	const wrong = "What can go wrong, and what the adapter does then"
	row := manualSection(t, "ibkr-adapter.md", wrong)
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "internal", "gatewayheal", "heal.go"))
	if err != nil {
		t.Fatal(err)
	}
	reasons := []string{"login-problem", "order-busy", "guard-unreadable", "owner-stopped"}
	for _, r := range reasons {
		if !strings.Contains(string(src), `"`+r+`"`) {
			t.Fatalf("the healer no longer says %q; update the manual's hand-restart warning", r)
		}
	}
	requireIn(t, row, wrong, regexp.QuoteMeta("never restart the Gateway by hand while that row is `"+reasons[0]+"`, `"+reasons[1]+"`, `"+reasons[2]+"` or `"+reasons[3]+"`"), "that a hand restart must not override the healer's refusals")
	for _, file := range []string{"server.md", "ibkr-adapter.md", "alerts-and-dashboard.md"} {
		text := read(file)
		if file != "server.md" && !strings.Contains(text, "Gateway healer") {
			t.Errorf("%s does not point to the server manual's Gateway healer section", file)
		}
		for _, old := range []string{"For the IBKR-unreachable notice, let the scheduled window finish", "Let the scheduled window finish; the Gateway healer", "Let the scheduled window finish. The Gateway healer", "outside any scheduled IBKR window", "reporter can also page Gateway logged out", "The healer acts only at a scheduled window's end |"} {
			if strings.Contains(text, old) {
				t.Errorf("%s retains obsolete link-only notice %q", file, old)
			}
		}
	}
}
