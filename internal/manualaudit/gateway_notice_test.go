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
	// The healer may not have run for this outage (it acts only on exit 3 with
	// the restart remedy), so no stand-down row permits a hand restart: the
	// hand-over check comes first (server.md, "The Gateway is logged out").
	for _, want := range []string{"If its newest row for this outage is", "Otherwise, inside a scheduled IBKR window, wait for the Gateway healer.", "outside a window, with any other row or no row for this outage, restart by hand only after, in order: the adapters kept stopped; the healer inactive or failed (not while it runs); its newest row re-read: no stand-down row, no adapter-start step, every adapter still stopped; then the server manual's hand-over check showing nothing outstanding", "If any of these cannot be established, do not restart", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "RelayCloseTimeout", "Then check IBKR's system status, restart the Gateway", "[The Gateway is logged out](server.md#the-gateway-is-logged-out), its \"Gateway healer\" part"} {
		if !strings.Contains(overview, want) {
			t.Errorf("alerts-and-dashboard.md lacks conditional overview remedy %q", want)
		}
	}
	// The command is the Gateway unit the healer restarts (gatewayheal.GatewayUnit).
	restart := "sudo systemctl restart " + strings.TrimSuffix(gatewayheal.GatewayUnit, ".service")
	const logout = "The Gateway is logged out"
	section := manualSection(t, "server.md", logout)
	for _, want := range []string{"Inside a scheduled IBKR window", "If its newest row for this outage is", "do not restart by hand, whatever the hand-over check shows", "Any other row, or no row for this outage, permits nothing by itself: outside a window, restart by hand only after, in order", "keep every adapter that uses this Gateway stopped", "systemctl is-active", "do not restart while it says `activating` or `active`", "read its journal again", "its newest row for this outage is now `login-problem`, `order-busy`, `guard-unreadable` or `owner-stopped`", "`step=adapter-start`", "any adapter that uses this Gateway is not `inactive` or `failed`", "Do not try to cut the healer short", "then the **hand-over check** shows nothing outstanding", "the folder and its `pending.json.lock` present", "no `pending.json.handover` means no hand-over", "RelayCloseTimeout", "If any of these cannot be established, do not restart; stop and tell the developer. Then check IBKR's system status", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "only when an adapter stops at the end of a scheduled window", restart} {
		requireIn(t, section, logout, regexp.QuoteMeta(want), "the link-only remedy "+want)
	}
	// The hand restart never vetoes a running healer: a reset-failed after the
	// healer's last check cannot cancel its adapter start, and the reset makes
	// the healer write owner-stopped, a row that forbids the restart; the
	// procedure waits for the healer and reads its row again instead
	// (server.md, "Gateway healer").
	for _, file := range []string{"server.md", "alerts-and-dashboard.md"} {
		for _, veto := range []string{"veto it with", "healer finished or vetoed"} {
			if strings.Contains(read(file), veto) {
				t.Errorf("%s still has the hand restart veto a running healer (%q)", file, veto)
			}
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
