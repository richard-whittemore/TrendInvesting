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
// 0026, "Amendment (2026-10-22, owner): an order the adapter can never send
// is retired"). The four order chapters also say never to approve a fresh
// run on the notice alone; the alerts chapter carries the IBKR check.
//
// Each wanted phrase is checked inside one cell of the retirement row only:
// the row is found by its own leading cell and ends at the line's end, and the
// cell is the operator's action (the alerts chapter: the notice's wording). A
// chapter can carry the same phrase in another row, and the order-lifecycle
// row carries it in its description cell too, so a wider search would miss a
// reworded action.
func TestRetirementNoticeChaptersKeepTheIBKRCheck(t *testing.T) {
	const ibkrCheck = "open orders and executions by orderref"
	const noFreshRun = "never approve a fresh run"
	files := map[string]string{}
	for _, tc := range []struct {
		file, start string
		cell        int
		want        []string
	}{
		{"docs/manual/paper-trading.md", "| The link stayed down past the end of the order's day |", 2, []string{ibkrCheck, noFreshRun}},
		{"docs/manual/ibkr-adapter.md", `| "was released for the session of ... not today's" with "its session is over" |`, 2, []string{ibkrCheck}},
		{"docs/manual/ibkr-adapter.md", "| Gateway is down when an order is due |", 2, []string{ibkrCheck, noFreshRun}},
		{"docs/manual/boost.md", "| The routine message `<account>: order <id> retired (...)` arrived.", 2, []string{ibkrCheck, noFreshRun}},
		{"docs/manual/order-lifecycle.md", "| Routine message `<account>: order <client order ID> retired (<reason>)`", 2, []string{ibkrCheck, noFreshRun}},
		{"docs/manual/alerts-and-dashboard.md", "| An order the adapter never sent was retired:", 1, []string{ibkrCheck}},
	} {
		raw := readRepoFile(t, tc.file)
		files[tc.file] = raw
		if n := strings.Count(raw, "\n"+tc.start); n != 1 {
			t.Errorf("%s has %d rows starting %q, want 1", tc.file, n, tc.start)
			continue
		}
		_, rest, _ := strings.Cut(raw, "\n"+tc.start)
		line, _, _ := strings.Cut(rest, "\n")
		row := strings.TrimSpace(tc.start + line)
		cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(row, "| "), " |"), " | ")
		if len(cells) != 3 {
			t.Errorf("%s row %q has %d cells, want 3", tc.file, tc.start, len(cells))
			continue
		}
		cell := strings.ToLower(strings.Join(strings.Fields(cells[tc.cell]), " "))
		for _, want := range tc.want {
			if !strings.Contains(cell, want) {
				t.Errorf("%s row %q lacks %q in cell %d", tc.file, tc.start, want, tc.cell)
			}
		}
	}
	for file, raw := range files {
		text := strings.ToLower(strings.Join(strings.Fields(raw), " "))
		for _, stale := range []string{
			"nothing for the order", "unless the notice says",
			"| nothing ([order lifecycle]", "nothing for `session over`",
		} {
			if strings.Contains(text, stale) {
				t.Errorf("%s still says %q", file, stale)
			}
		}
	}
}
