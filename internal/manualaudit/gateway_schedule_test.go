package manualaudit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The Gateway window times the server manual states are read from what owns
// them and required in the section that states them (docs/development.md,
// "Source comment standard"; manual chapter server.md). The restart times are
// provision.sh's settings files, which the reporter and the IBC render
// default the joint Gateway to; the IBKR schedule is the shipped example the
// adapters, the reporter and the healer read; the reporter's window lead and
// tails are its own constants, and the "by default" window spans the manual
// gives are the joint Gateway's.

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// provisionedSetting reads one KEY=value line from the settings file that
// deploy/provision.sh writes through the heredoc opened by marker.
func provisionedSetting(t *testing.T, marker, key string) string {
	t.Helper()
	text := readRepoFile(t, "deploy/provision.sh")
	_, rest, ok := strings.Cut(text, marker)
	if !ok {
		t.Fatalf("deploy/provision.sh has no %q", marker)
	}
	body, _, ok := strings.Cut(rest, "\nCONF\n")
	if !ok {
		t.Fatalf("deploy/provision.sh: the settings after %q do not end in CONF", marker)
	}
	found := regexp.MustCompile(`(?m)^`+key+`=(.+)$`).FindAllStringSubmatch(body, -1)
	if len(found) != 1 {
		t.Fatalf("deploy/provision.sh: %d lines set %s after %q; want exactly one", len(found), key, marker)
	}
	return strings.TrimSpace(found[0][1])
}

// requireEveryMatch fails unless the pattern, which has one capture group,
// matches somewhere in the section and every match captures want exactly. The
// pattern is case-sensitive, unlike requireIn and requireEvery.
func requireEveryMatch(t *testing.T, section, sectionName, pattern, want, what string) {
	t.Helper()
	matches := regexp.MustCompile(pattern).FindAllStringSubmatch(section, -1)
	if len(matches) == 0 {
		t.Errorf("manual section %q never states %s (looked for /%s/)", sectionName, what, pattern)
		return
	}
	for _, m := range matches {
		if m[1] != want {
			t.Errorf("manual section %q states %s as %q in %q; the code says %q", sectionName, what, m[1], m[0], want)
		}
	}
}

func clock12(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse("3:04 PM", s)
	if err != nil {
		t.Fatalf("%q is not a 12-hour clock time: %v", s, err)
	}
	return at
}

func clock24(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse("15:04", s)
	if err != nil {
		t.Fatalf("%q is not a 24-hour clock time: %v", s, err)
	}
	return at
}

func TestServerManualStatesTheGatewayRestartTimes(t *testing.T) {
	const (
		jointMarker = `"$etc/gateway.env" <<CONF`
		iraMarker   = `"$etc/gateway-trad-ira.env" <<CONF`
	)
	jointNight := provisionedSetting(t, jointMarker, "TI_GATEWAY_RESTART_TIME")
	jointCold := provisionedSetting(t, jointMarker, "TI_GATEWAY_COLD_RESTART")
	iraNight := provisionedSetting(t, iraMarker, "TI_GATEWAY_RESTART_TIME")
	iraCold := provisionedSetting(t, iraMarker, "TI_GATEWAY_COLD_RESTART")
	clock12(t, jointNight)
	clock12(t, iraNight)
	clock24(t, jointCold)
	clock24(t, iraCold)

	// The reporter and the IBC render default to the joint Gateway's times, and
	// the manual's "by default" window times are computed from them.
	for _, c := range []struct{ file, night, cold string }{
		{"cmd/reporter/gateway.go", `pick("TI_GATEWAY_RESTART_TIME", "` + jointNight + `")`, `pick("TI_GATEWAY_COLD_RESTART", "` + jointCold + `")`},
		{"deploy/libexec/render-ibc-config.sh", `${TI_GATEWAY_RESTART_TIME:-` + jointNight + `}`, `${TI_GATEWAY_COLD_RESTART:-` + jointCold + `}`},
	} {
		text := readRepoFile(t, c.file)
		for _, want := range []string{c.night, c.cold} {
			if !strings.Contains(text, want) {
				t.Errorf("%s no longer defaults the joint Gateway to %s; the manual's default times follow provision.sh, so reconcile them", c.file, want)
			}
		}
	}

	const units = "The units and timers"
	table := manualSection(t, "server.md", units)
	timePat := `([0-9]{1,2}:[0-9]{2}(?: [AP]M)?)`
	requireEveryMatch(t, table, units, `IBC restarts the Gateway nightly at `+timePat, jointNight, "the joint Gateway's nightly restart")
	requireEveryMatch(t, table, units, `logs in again from cold every Sunday at `+timePat, jointCold, "the joint Gateway's Sunday cold restart")
	requireEveryMatch(t, table, units, `restarts as the joint one does, nightly at `+timePat, iraNight, "the Traditional IRA Gateway's nightly restart")
	requireEveryMatch(t, table, units, `and from cold on Sunday at `+timePat, iraCold, "the Traditional IRA Gateway's Sunday cold restart")

	const ira = "The Traditional IRA's Gateway"
	own := manualSection(t, "server.md", ira)
	requireEveryMatch(t, own, ira, `Traditional IRA restarts at \*\*`+timePat+`\*\* nightly`, iraNight, "the Traditional IRA Gateway's nightly restart")
	requireEveryMatch(t, own, ira, `nightly and \*\*`+timePat+`\*\* on Sunday`, iraCold, "the Traditional IRA Gateway's Sunday cold restart")
	requireEveryMatch(t, own, ira, `the joint keeps `+timePat+` and`, jointNight, "the joint Gateway's nightly restart")
	requireEveryMatch(t, own, ira, `the joint keeps [0-9:]+ [AP]M and `+timePat, jointCold, "the joint Gateway's Sunday cold restart")

	const hand = "What you start by hand"
	byHand := manualSection(t, "server.md", hand)
	requireEveryMatch(t, byHand, hand, `joint Gateway logs in again at `+timePat, jointCold, "the joint Gateway's Sunday login")
	requireEveryMatch(t, byHand, hand, `the Traditional IRA's at `+timePat, iraCold, "the Traditional IRA Gateway's Sunday login")

	const out = "The Gateway is logged out"
	logout := manualSection(t, "server.md", out)
	requireEveryMatch(t, logout, out, `the nightly restart at `+timePat+` logs in again`, jointNight, "the joint Gateway's nightly restart")

	// The reporter's restart windows: a lead before the restart and a tail after
	// it (cmd/reporter/gateway.go), shown at the default times.
	lead := wholeUnits(t, durationConst(t, "cmd/reporter/gateway.go", "gatewayWindowLead"), time.Minute)
	nightTail := wholeUnits(t, durationConst(t, "cmd/reporter/gateway.go", "gatewayNightlyWindowTail"), time.Minute)
	coldTail := wholeUnits(t, durationConst(t, "cmd/reporter/gateway.go", "gatewayColdWindowTail"), time.Minute)
	grace := wholeUnits(t, durationConst(t, "cmd/reporter/gateway.go", "gatewayPagesAfter"), time.Minute)
	requireEvery(t, logout, out, `{N} minutes before to`, bare(lead), "the lead of the reporter's restart windows")
	requireEvery(t, logout, out, `{N} minutes after the nightly restart`, bare(nightTail), "the tail of the nightly restart window")
	requireEvery(t, logout, out, `{N} minutes after the Sunday cold restart`, bare(coldTail), "the tail of the Sunday cold restart window")
	requireEvery(t, logout, out, `retain the {N}[ -]minute detection grace`, bare(grace), "the Gateway logout detection grace")
	span := func(start time.Time, before, after int) string {
		return start.Add(-time.Duration(before)*time.Minute).Format("15:04") + "–" + start.Add(time.Duration(after)*time.Minute).Format("15:04")
	}
	requireEveryMatch(t, logout, out, `nightly restart \(([0-9:–]+) by default\)`, span(clock12(t, jointNight), lead, nightTail), "the nightly restart window at the default time")
	requireEveryMatch(t, logout, out, `Sunday cold restart \(([0-9:–]+)\)`, span(clock24(t, jointCold), lead, coldTail), "the Sunday cold restart window at the default time")
}

func durationConst(t *testing.T, file, name string) time.Duration {
	t.Helper()
	n, unit := goConst(t, file, name)
	return time.Duration(n) * unit
}

func TestServerManualStatesTheShippedIBKRSchedule(t *testing.T) {
	var shipped struct {
		Windows []struct {
			Days  []string `json:"days"`
			Start string   `json:"start"`
			End   string   `json:"end"`
			Zone  string   `json:"zone"`
		} `json:"windows"`
	}
	if err := json.Unmarshal([]byte(readRepoFile(t, "deploy/etc/ibkr-maintenance.json.example")), &shipped); err != nil {
		t.Fatal(err)
	}
	if len(shipped.Windows) != 3 {
		t.Fatalf("the shipped IBKR schedule has %d windows; the manual describes a daily, a Saturday and a Sunday window, so rewrite it", len(shipped.Windows))
	}
	names := map[string]string{"daily": "daily", "Sat": "Saturday", "Sun": "Sunday"}
	var parts []string
	for _, w := range shipped.Windows {
		if len(w.Days) != 1 || names[w.Days[0]] == "" || w.Zone != "America/New_York" {
			t.Fatalf("the shipped IBKR schedule has a window the manual does not describe: %+v", w)
		}
		parts = append(parts, names[w.Days[0]]+" "+w.Start+"–"+w.End)
	}
	daily, sat, sun := shipped.Windows[0], shipped.Windows[1], shipped.Windows[2]
	if daily.Days[0] != "daily" || sat.Days[0] != "Sat" || sun.Days[0] != "Sun" {
		t.Fatalf("the shipped IBKR schedule is not daily, Saturday, Sunday in that order")
	}
	// The daily window crosses midnight, so its end meets Saturday's start and
	// Friday's window, the whole of Saturday and Sunday's window are one weekend
	// window.
	if minutesOf(t, daily.Start) <= minutesOf(t, daily.End) || minutesOf(t, daily.End) <= 0 {
		t.Fatalf("the shipped daily IBKR window %s–%s does not cross midnight; the manual's weekend window needs it to", daily.Start, daily.End)
	}
	if sat.Start != "00:00" || sat.End != "24:00" || sun.Start != "00:00" {
		t.Fatalf("the shipped IBKR schedule no longer makes one weekend window from Friday's daily start; the manual says it does")
	}
	schedule := parts[0] + ", " + parts[1] + " and " + parts[2] + " America/New_York"
	weekend := "from Friday " + daily.Start + " to Sunday " + sun.End

	const out = "The Gateway is logged out"
	logout := manualSection(t, "server.md", out)
	requireIn(t, logout, out, regexp.QuoteMeta("The shipped example gives "+schedule+", merged into one weekend window "+weekend), "the shipped IBKR schedule")

	// The daily window is the nightly reset the manual calls the reset window.
	// The start program and the reporter apply it from literals of their own,
	// not from the schedule file, so each is checked against the shipped daily
	// window; only the healer's "adapter schedule" sentence follows the file.
	reset := daily.Start + "–" + daily.End
	requireResetLiteralsAgree(t, daily.Start, daily.End)
	const ira = "The Traditional IRA's Gateway"
	requireEveryMatch(t, manualSection(t, "server.md", ira), ira, `reset window, \*\*([0-9:–]+) ET\*\*`, reset, "the joint Gateway's IBKR reset window")
	requireEveryMatch(t, logout, out, `Between \*\*([0-9:]+ and [0-9:]+) America/New_York\*\*`, daily.Start+" and "+daily.End, "the nightly session reset hours")
	requireEveryMatch(t, logout, out, `refusal lies in a ([0-9:–]+) ET night`, reset, "the night a persisted reset wait must lie in")
	requireEveryMatch(t, logout, out, `from ([0-9:]+ to that night’s first [0-9:]+) ET`, daily.Start+" to that night’s first "+daily.End, "the night a reset-wait notice is quiet")
	requireEveryMatch(t, logout, out, `capped at ([0-9:]+) ET`, daily.End, "the cutoff of the reset wait")
	requireEveryMatch(t, logout, out, `Inside the adapter schedule, ([0-9:–]+) ET,`, reset, "the adapter schedule the healer waits out")
	const wrong = "What can go wrong, and what happens then"
	requireEveryMatch(t, manualSection(t, "server.md", wrong), wrong, `Outside the nightly reset window \(([0-9:]+ to [0-9:]+) ET\)`, daily.Start+" to "+daily.End, "the nightly reset window of a wrong password")
	requireEveryMatch(t, manualSection(t, "server.md", wrong), wrong, `During the nightly reset window \(([0-9:]+ to [0-9:]+) ET\)`, daily.Start+" to "+daily.End, "the nightly reset window of a refused login")
	requireEveryMatch(t, manualSection(t, "server.md", wrong), wrong, `capped at ([0-9:]+) ET`, daily.End, "the cutoff of the reset wait")
	requireEveryMatch(t, manualSection(t, "server.md", wrong), wrong, `between ([0-9:]+ and the first [0-9:]+) ET`, daily.Start+" and the first "+daily.End, "the night a reset-wait notice is quiet")
}

func minutesOf(t *testing.T, clock string) int {
	t.Helper()
	h, m, ok := strings.Cut(clock, ":")
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil {
		t.Fatalf("%q is not HH:MM", clock)
	}
	return hh*60 + mm
}

func clockOf(mins int) string { return fmt.Sprintf("%02d:%02d", mins/60, mins%60) }

// codeMatches returns every match of the pattern in the file's code, with
// line comments removed so a comment quoting an old expression is not read, and
// fails when there is none: the expression's shape is gone.
func codeMatches(t *testing.T, file, pattern, what string) [][]string {
	t.Helper()
	code := regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(readRepoFile(t, file), "")
	matches := regexp.MustCompile(pattern).FindAllStringSubmatch(code, -1)
	if len(matches) == 0 {
		t.Fatalf("%s no longer has %s; reconcile the manual's reset window with it and update this test", file, what)
	}
	return matches
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// requireResetLiteralsAgree reads the New York reset hours out of the places
// that apply them as literals (code only, every match) and fails unless each is
// the shipped daily window (server.md, "The Gateway is logged out"), or when an
// expression's shape is gone, so a changed literal is reconciled with the
// schedule and the manual together. The start program and the reporter bound
// the night with "minute >= 60 && minute < 23*60+40"; the reporter ends a night
// at a time.Date hour on the day it rolls to from the start literal; the start
// program's cutoff is midnight plus a duration, rolled to the next day from the
// start's hour.
func requireResetLiteralsAgree(t *testing.T, start, end string) {
	t.Helper()
	for _, file := range []string{"cmd/gateway-start/main.go", "cmd/reporter/gatewayjournal.go"} {
		for _, m := range codeMatches(t, file, `(?:minute|mins) >= (\d+) && (?:minute|mins) < (\d+)\*60\+(\d+)`, "the reset night's literal bounds") {
			if got := clockOf(atoi(t, m[1])); got != end {
				t.Errorf("%s ends the reset night at %s; the shipped schedule and the manual say %s, so reconcile them", file, got, end)
			}
			if got := clockOf(atoi(t, m[2])*60 + atoi(t, m[3])); got != start {
				t.Errorf("%s starts the reset night at %s; the shipped schedule and the manual say %s, so reconcile them", file, got, start)
			}
		}
	}
	const journal = "cmd/reporter/gatewayjournal.go"
	for _, m := range codeMatches(t, journal, `mins >= (\d+)\*60\+(\d+) \{\s*day\+\+`, "the roll of a night's end to the next day") {
		if got := clockOf(atoi(t, m[1])*60 + atoi(t, m[2])); got != start {
			t.Errorf("%s moves the night to the next day from %s; the shipped schedule says %s, so reconcile them", journal, got, start)
		}
	}
	for _, m := range codeMatches(t, journal, `time\.Date\(at\.Year\(\), at\.Month\(\), day, (\d+), (\d+), 0, 0, at\.Location\(\)\)`, "the time that ends a night") {
		if got := clockOf(atoi(t, m[1])*60 + atoi(t, m[2])); got != end {
			t.Errorf("%s ends a night at %s; the shipped schedule and the manual say %s, so reconcile them", journal, got, end)
		}
	}
	const cutFile = "cmd/gateway-start/reset.go"
	for _, m := range codeMatches(t, cutFile, `midnight\.Add\((\d*) ?\*? ?time\.(Hour|Minute)\)`, "the cutoff as midnight plus a duration") {
		n := 1
		if m[1] != "" {
			n = atoi(t, m[1])
		}
		if m[2] == "Hour" {
			n *= 60
		}
		if got := clockOf(n); got != end {
			t.Errorf("%s cuts the reset night off at %s; the shipped schedule and the manual say %s, so reconcile them", cutFile, got, end)
		}
	}
	for _, m := range codeMatches(t, cutFile, `et\.Hour\(\) == (\d+)`, "the hour that rolls the cutoff to the next day") {
		if want := minutesOf(t, start) / 60; atoi(t, m[1]) != want {
			t.Errorf("%s rolls the cutoff to the next day from hour %s; the shipped window starts in hour %d, so reconcile them", cutFile, m[1], want)
		}
	}
}
