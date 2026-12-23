package manualaudit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/gatewayheal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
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
	overview, _, ok = strings.Cut(overview, "Each Gateway has one owning reporter.")
	if !ok {
		t.Fatal("alerts-and-dashboard.md lacks the end of the link-only notice overview")
	}
	// The notice fails closed unconditionally: the refusal comes first, the
	// healer journal is read for diagnosis, the owner waits for the healer
	// inside a window and otherwise tells the developer (server.md, "The
	// Gateway is logged out").
	for _, want := range []string{"Do not restart the Gateway or start the adapters yourself.", "Read the healer journal", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service", "inside a scheduled IBKR window, wait for the Gateway healer", "otherwise stop and tell the developer", "give them the healer's row", "[The Gateway is logged out](server.md#the-gateway-is-logged-out)"} {
		if !strings.Contains(overview, want) {
			t.Errorf("alerts-and-dashboard.md lacks overview remedy %q", want)
		}
	}
	refuseNoRestart(t, "alerts-and-dashboard.md's link-only overview", overview)
	// The IRA's restart command belongs to its logged-out alert only.
	if alerts := read("alerts-and-dashboard.md"); strings.Contains(alerts, "The IRA's remedy names") || !strings.Contains(alerts, "The IRA's logged-out alert, and only that alert, names `sudo systemctl restart ti-gateway@trad-ira`") {
		t.Error("alerts-and-dashboard.md does not scope the IRA's restart command to its logged-out alert")
	}
	// The command is the Gateway unit the healer restarts (gatewayheal.GatewayUnit).
	restart := "sudo systemctl restart " + strings.TrimSuffix(gatewayheal.GatewayUnit, ".service")
	const logout = "The Gateway is logged out"
	section := manualSection(t, "server.md", logout)
	for _, want := range []string{"Inside a scheduled IBKR window", "**Do not restart the Gateway by hand for this notice**, inside a window or out of one", "do not start or restart the affected adapters either", "stop and tell the developer", "give them the healer's newest row", "for diagnosis only", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "only when an adapter stops at the end of a scheduled window"} {
		requireIn(t, section, logout, regexp.QuoteMeta(want), "the link-only remedy "+want)
	}
	// No hand-restart procedure for the IBKR-unreachable notice: no check the
	// owner can run by hand excludes a queued healer start, an earlier adapter
	// start in the outage or a lost hand-over record, so the notice stops for
	// a person (server.md, "The Gateway is logged out").
	_, unreachable, ok := strings.Cut(section, "For the IBKR-unreachable notice")
	if !ok {
		t.Fatal("server.md lacks the IBKR-unreachable notice's part")
	}
	unreachable, _, ok = strings.Cut(unreachable, "Only matching login, reset-wait")
	if !ok {
		t.Fatal("server.md lacks the end of the IBKR-unreachable notice's part")
	}
	refuseNoRestart(t, "server.md's IBKR-unreachable part", unreachable)
	// Every row that names the notice, in every chapter, gives the page's own
	// remedy and no restart, and so does the page itself, for the joint
	// Gateway and an instance's (docs/manual/alerts-and-dashboard.md,
	// "Pushover details").
	title := namesTitle("%s: IB Gateway is logged in but IBKR's servers are unreachable")
	do := strings.TrimSuffix(report.WhatToDo("synthetic: IB Gateway is logged in but IBKR's servers are unreachable"), ".")
	named := 0
	for _, row := range manualRows(t, repoRoot(t)) {
		if cs := cells(row); len(cs) < 2 || !title.MatchString(cs[0]) {
			continue
		}
		named++
		if !strings.Contains(plainText(row), do) {
			t.Errorf("a row naming the IBKR-unreachable notice lacks the page's remedy %q: %s", do, row)
		}
		refuseNoRestart(t, "a row naming the IBKR-unreachable notice", row)
	}
	if named < 3 {
		t.Errorf("found %d rows naming the IBKR-unreachable notice, want the two alerts tables' and the server table's", named)
	}
	for _, page := range []string{"synthetic: IB Gateway is logged in but IBKR's servers are unreachable", "synthetic: IB Gateway (trad-ira) is logged in but IBKR's servers are unreachable"} {
		refuseNoRestart(t, "the page for "+page, report.WhatToDo(page))
	}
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

// refuseNoRestart fails unless text refuses a hand restart and gives no
// Gateway restart, no adapter start and no pointer to the Gateway healer's
// procedure, whose stand-down steps restart both (server.md, "Gateway
// healer").
func refuseNoRestart(t *testing.T, what, text string) {
	t.Helper()
	text = plainText(text)
	if !regexp.MustCompile(`(?i)do not restart the Gateway`).MatchString(text) {
		t.Errorf("%s does not refuse a hand restart: %s", what, text)
	}
	if m := regexp.MustCompile(`(?i)follow[^.]*(Gateway healer|server manual)`).FindString(text); m != "" {
		t.Errorf("%s points to the healer's procedure (%q)", what, m)
	}
	for _, command := range []string{"systemctl restart", "systemctl start", "reset-failed"} {
		if strings.Contains(text, command) {
			t.Errorf("%s still gives %q", what, command)
		}
	}
}
