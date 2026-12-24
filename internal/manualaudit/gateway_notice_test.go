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

// The unreachable notice itself gives the refusal, diagnostic journal,
// scheduled wait and developer hand-off (docs/manual/alerts-and-dashboard.md,
// "Pushover details"). No part of it sends the owner to a restart procedure.
func TestGatewayUnreachableNoticeManualRemedy(t *testing.T) {
	read := func(file string) string {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", file))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(raw)), " ")
	}
	alerts := read("alerts-and-dashboard.md")
	_, overview, ok := strings.Cut(alerts, "The link-only notice reports")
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
	for _, want := range []string{
		"Do not restart the Gateway or start the adapters yourself.",
		"Read the healer journal",
		"journalctl -u ti-gateway-heal@ti-adapter-boost.service.service",
		"journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service",
		"inside a scheduled IBKR window, wait for the Gateway healer",
		"otherwise stop and tell the developer",
		"give them the healer's row",
	} {
		if !strings.Contains(overview, want) {
			t.Errorf("alerts-and-dashboard.md lacks overview remedy %q", want)
		}
	}
	refuseNoRestart(t, "alerts-and-dashboard.md's link-only overview", overview)
	// The IRA's restart command belongs to its logged-out alert only.
	if strings.Contains(alerts, "The IRA's remedy names") || !strings.Contains(alerts, "The IRA's logged-out alert, and only that alert, names `sudo systemctl restart ti-gateway@trad-ira`") {
		t.Error("alerts-and-dashboard.md does not scope the IRA's restart command to its logged-out alert")
	}
	// The command is the Gateway unit the healer restarts (gatewayheal.GatewayUnit).
	restart := "sudo systemctl restart " + strings.TrimSuffix(gatewayheal.GatewayUnit, ".service")
	const logout = "The Gateway is logged out"
	section := manualSection(t, "server.md", logout)
	for _, want := range []string{
		"**After `guard-unreadable`.** If an IBKR-unreachable notice is open",
		"**What you do when paged for a logout.**",
		"Inside a scheduled IBKR window",
		"**Do not restart the Gateway by hand for this notice**, inside a window or out of one",
		"do not start or restart the affected adapters either",
		"stop and tell the developer",
		"give them the healer's newest row",
		"for diagnosis only",
		"journalctl -u ti-gateway-heal@ti-adapter-boost.service.service",
		"only when an adapter stops at the end of a scheduled window",
	} {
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
	requireRecoveryJournals(t, unreachable)
	if strings.Contains(alerts, "its page carries the cell's whole remedy") {
		t.Error("Pushover details still says the page includes the stand-down explanation")
	}
	// Every row that names the notice, in every chapter, gives the page's own
	// remedy and no restart, and so does the page itself, for the joint
	// Gateway and an instance's (docs/manual/alerts-and-dashboard.md,
	// "Pushover details").
	title := namesTitle("%s: IB Gateway is logged in but IBKR's servers are unreachable")
	do := strings.TrimSuffix(report.WhatToDo("synthetic: IB Gateway is logged in but IBKR's servers are unreachable"), ".")
	server := manualSection(t, "server.md", "What can go wrong, and what happens then")
	if !title.MatchString(server) {
		t.Fatal("server.md lacks the IBKR-unreachable troubleshooting row")
	}
	named := 0
	for _, row := range manualRows(t, repoRoot(t)) {
		if !title.MatchString(row) {
			continue
		}
		named++
		// A shared row serves both accounts, so it names both healers.
		if !strings.Contains(row, "The Traditional IRA's healer journal is `journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`.") {
			t.Errorf("a row naming the IBKR-unreachable notice names only Boost's healer journal: %.90s", row)
		}
		if strings.Contains(server, strings.Join(strings.Fields(row), " ")) {
			requireRecoveryJournals(t, row)
		}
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
	if m := unsafeAdvice(text); m != "" {
		t.Errorf("%s gives restart advice or points to a procedure (%q)", what, m)
	}
	text = plainText(text)
	if !regexp.MustCompile(`(?i)do not restart the Gateway`).MatchString(text) {
		t.Errorf("%s does not refuse a hand restart: %s", what, text)
	}
	for _, command := range []string{"systemctl restart", "systemctl start", "reset-failed"} {
		if strings.Contains(text, command) {
			t.Errorf("%s still gives %q", what, command)
		}
	}
}

// Check link targets before plainText removes them. Exclude only the
// refusal itself so a later instruction cannot undo it.
func unsafeAdvice(text string) string {
	if m := regexp.MustCompile(`(?i)server\.md|the Gateway is logged out|follow[^.]*(Gateway healer|server manual)`).FindString(text); m != "" {
		return m
	}
	text = strings.NewReplacer(
		"Do not restart the Gateway or start the adapters yourself.", "",
		"Do not restart the Gateway by hand for this notice", "",
		"do not start or restart the affected adapters either", "",
	).Replace(plainText(text))
	return regexp.MustCompile(`(?i)\b(re)?start (the |its |that |this )?(affected )?(Boost's |the Traditional IRA's |IRA's )?(IB )?(Gateway|adapters?|ti-adapter\S*|ti-gateway\S*)\b|\bsystemctl\b[^.;]*\b(re)?start\b`).FindString(text)
}

func TestUnreachableRemedyRejectsRestartAdvice(t *testing.T) {
	for _, advice := range []string{
		`follow server.md, “Gateway healer”`,
		`Remedy (docs/manual/server.md, "The Gateway is logged out")`,
		`See [the steps](server.md#the-gateway-is-logged-out)`,
		"Restart the Gateway by hand.",
		"Then start the adapter.",
		"Then restart its Gateway.",
		"Then restart that Gateway.",
		"Start its adapter.",
		"Restart IB Gateway.",
		"Restart the IB Gateway.",
		"Then start ti-adapter-boost.",
		"Restart this Gateway.",
		"Start Boost's adapter.",
		"Restart ti-gateway@trad-ira.",
		"sudo systemctl --job-mode=fail restart ti-gateway.service",
	} {
		if unsafeAdvice("Do not restart the Gateway or start the adapters yourself. "+advice) == "" {
			t.Errorf("accepted %q after the refusal", advice)
		}
	}
}

func requireRecoveryJournals(t *testing.T, text string) {
	t.Helper()
	for _, pair := range []string{
		"Boost: `journalctl -u ti-gateway.service` and `journalctl -u ti-adapter-boost.service`",
		"Traditional IRA: `journalctl -u ti-gateway@trad-ira.service` and `journalctl -u ti-adapter@trad-ira.service`",
	} {
		if !strings.Contains(text, pair) {
			t.Errorf("server.md's unreachable remedy lacks recovery journals for %s", pair)
		}
	}
}

// The adapter's stop and troubleshooting tables can be reached from a
// failed-unit page while the same Gateway's unreachable notice is open
// (docs/manual/ibkr-adapter.md, "Scheduled interruptions and stopping during a wait").
func TestAdapterRecoveryDefersToUnreachableNotice(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", "ibkr-adapter.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, tables, ok := strings.Cut(string(raw), "## Every stop, and the command that settles it\n")
	if !ok {
		t.Fatal("missing adapter stops table")
	}
	recovery := regexp.MustCompile(`(?i)\b(re)?start|stood down|stands?[ -]down|gateway-heal|IBKR's servers are unreachable|MaintenanceExpired|RelayCloseTimeout`)
	// The precedence is this account's Gateway's notice only, and refuses
	// starts, never containment: an IRA notice must not delay stopping and
	// cancelling a working Boost sell (states-and-kill-switch.md, "Selling
	// by hand safely").
	const precedence = "While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply."
	if strings.Contains(string(raw), "An open IBKR-unreachable notice takes precedence") {
		t.Error("adapter manual keeps the blanket notice precedence that defers containment")
	}
	var maintenance, timeout, behaviour bool
	for _, line := range strings.Split(tables, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "|") {
			behaviour = false
			continue
		}
		// The scheduled-interruption table describes what the adapter
		// does, not what the owner does: no remedy column.
		if strings.HasPrefix(trimmed, "| Loss occurs |") {
			behaviour = true
		}
		if behaviour {
			if strings.Contains(line, "IBKR-unreachable notice") {
				t.Errorf("adapter behaviour row carries an owner instruction: %.70q", line)
			}
			continue
		}
		if !recovery.MatchString(line) {
			continue
		}
		// A row shared by both accounts must not send an IRA recovery to
		// Boost's adapter: the precedence is per account's Gateway.
		if strings.Contains(line, "start ti-adapter-boost") && !strings.Contains(line, "start ti-adapter@trad-ira") && !strings.Contains(line, "Boost's adapter") {
			t.Errorf("shared adapter row starts only Boost's adapter: %.70q", line)
		}
		cs := cells(line)
		if len(cs) < 3 {
			t.Fatalf("incomplete adapter row: %s", line)
		}
		// Incomplete-reading alerts keep their diagnostic phone sentence
		// first (alerts-and-dashboard.md, "Pushover details"). No recovery
		// instruction may precede the refusal.
		remedy := plainText(cs[2])
		if strings.HasPrefix(remedy, "Check IB Gateway is logged in and reaches IBKR's servers (gateway login runbook)") {
			remedy = strings.TrimSpace(strings.TrimPrefix(remedy, firstSentence(remedy)))
		}
		if !strings.HasPrefix(remedy, precedence) {
			t.Errorf("adapter row %.70q lacks notice precedence before recovery", cs[0])
		}
		if strings.Contains(cs[0], "MaintenanceExpired") {
			maintenance = true
			if strings.Contains(line, "heal@*") ||
				!strings.Contains(remedy, "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service") ||
				!strings.Contains(remedy, "journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service") {
				t.Error("MaintenanceExpired must read only the affected Gateway's healer journal")
			}
		}
		if strings.Contains(cs[0], "RelayCloseTimeout") {
			timeout = true
		}
	}
	if !maintenance || !timeout {
		t.Fatal("missing MaintenanceExpired or RelayCloseTimeout row")
	}
}

// Both troubleshooting tables must give the phone's first instruction
// (alerts-and-dashboard.md, "Pushover details"). The shorter class table
// also needs to explain when the same title returns on a reminder.
func TestGatewayStartPrecautionManualRows(t *testing.T) {
	const format = "%s: IB Gateway may be failing to start"
	root := repoRoot(t)
	title := namesTitle(format)
	do := report.WhatToDo(placeholderTitle(format))
	for _, file := range []string{"alerts-and-dashboard.md", "server.md"} {
		raw, err := os.ReadFile(filepath.Join(root, "docs", "manual", file))
		if err != nil {
			t.Fatal(err)
		}
		rows := 0
		for _, row := range strings.Split(string(raw), "\n") {
			if !strings.HasPrefix(row, "|") || !title.MatchString(row) {
				continue
			}
			rows++
			cs := cells(row)
			if len(cs) >= 3 && firstSentence(cs[len(cs)-1]) != do {
				t.Errorf("%s: precaution instruction differs from phone %q: %s", file, do, row)
			}
			for _, want := range []string{"baseline", "reminder", "restart-only", "threshold"} {
				if !strings.Contains(strings.ToLower(row), want) {
					t.Errorf("%s: precaution row lacks %q: %s", file, want, row)
				}
			}
		}
		want := 1
		if file == "alerts-and-dashboard.md" {
			want = 2
		}
		if rows != want {
			t.Errorf("%s: found %d precaution rows, want %d", file, rows, want)
		}
	}
}
