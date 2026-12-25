package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/maintenance"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A maintenance window holds operational unit failures and Gateway logouts.
// The reporter and the OnFailure hook record each hold and recheck it on
// later firings (docs/manual/alerts-and-dashboard.md, "Maintenance windows").

// heldPrefix begins the channel part of a held record's key in a state
// file's sent times: held:<window's end>|<alert key>, valued at when it was
// held. The window's end is the note of which window held it.
const heldPrefix = "held:"

func heldKey(until time.Time, alertKey string) string {
	return channelKey(heldPrefix+until.UTC().Format(time.RFC3339), alertKey)
}

// holdAlert records that the window ending at until held the alert keyed
// alertKey at at.
func holdAlert(sent map[string]time.Time, until, at time.Time, alertKey string) {
	sent[heldKey(until, alertKey)] = at
}

// maintenanceFileDefault is where ti-maintenance writes the marker
// (deploy/maintenance.sh): a folder only root can write, which the reporter
// and the hook only read. A test replaces it.
var maintenanceFileDefault = "/run/ti-maintenance/maintenance.json"

// maintenancePath is the marker's path: -maintenance, else the default.
func maintenancePath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	return maintenanceFileDefault
}

// windowRead is when the window open at at ends (the zero time when none is
// open), and, when the marker is there but is not a window the reader can
// trust (unreadable, or not the one layout), what is wrong with it and a
// fingerprint of that content, so that it is said once. Nothing is removed:
// an expired marker already reads closed, and a start that replaces it must
// never be undone by a reader that read the old one. It also returns the
// marker's bytes it judged, so the ping can tell a replaced marker apart
// (alerts-and-dashboard.md, "Maintenance windows").
func windowRead(path string, at time.Time) (until time.Time, problem, fingerprint string, marker []byte) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, "", "", nil
	}
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		sum := sha256.Sum256([]byte("unreadable:" + err.Error()))
		return time.Time{}, "cannot be read (" + err.Error() + ")", hex.EncodeToString(sum[:6]), nil
	}
	m, verdict := maintenance.Judge(raw, at)
	switch verdict {
	case maintenance.Open:
		return m.Until, "", "", raw
	case maintenance.Invalid:
		sum := sha256.Sum256(raw)
		return time.Time{}, "is not a window ti-maintenance wrote (wrong layout, times that disagree, or longer than 30 minutes)", hex.EncodeToString(sum[:6]), raw
	}
	return time.Time{}, "", "", raw
}

// windowEnd is when the window open at at ends, or the zero time.
func windowEnd(path string, at time.Time) time.Time {
	until, _, _, _ := windowRead(path, at)
	return until
}

// sessionNear treats calendar errors as near, as pagingPolicy.route does,
// so an unknown date cannot silence a page (alerts-and-dashboard.md,
// "Paging invariant"). The route still reports the calendar error.
func sessionNear(at time.Time) bool {
	near, err := report.SessionNear(at)
	return near || err != nil
}

// unitFailure identifies a unit for Alert.Class before an invocation is known
// (alerts-and-dashboard.md, "Paging invariant").
func unitFailure(unit string) report.Alert {
	return report.Alert{Kind: report.KindUnitFailed, Key: report.UnitFailedKeyPrefix(unit)}
}

// gatewayHold checks a logout separately from a failed Gateway service
// (alerts-and-dashboard.md, "Maintenance windows").
func gatewayHold(at time.Time, window func() time.Time) time.Time {
	return holdFor(report.Alert{Kind: report.KindGatewayLoggedOut}, sessionNear(at), window)
}

// holdFor returns the end of the window holding a at this decision, or zero
// (alerts-and-dashboard.md, "Maintenance windows").
func holdFor(a report.Alert, near bool, window func() time.Time) time.Time {
	if window == nil || !report.HeldDuringMaintenance(a, near) {
		return time.Time{}
	}
	return window()
}

// held is one held record: the alert key, when it was held and the end of the
// window that held it.
type held struct {
	alertKey  string
	at, until time.Time
}

// takeHeld forgets the held records whose alert key begins with prefix and
// that were recorded before cutoff (all of them for the zero time), and
// returns them. A record made after cutoff is newer than whatever the caller
// knows and stays.
func takeHeld(sent map[string]time.Time, prefix string, cutoff time.Time) (taken []held) {
	for k, at := range sent {
		ch, alert, ok := strings.Cut(k, "|")
		if !ok || !strings.HasPrefix(ch, heldPrefix) || !strings.HasPrefix(alert, prefix) {
			continue
		}
		if !cutoff.IsZero() && !at.Before(cutoff) {
			continue
		}
		until, _ := time.Parse(time.RFC3339, strings.TrimPrefix(ch, heldPrefix))
		taken = append(taken, held{alertKey: alert, at: at, until: until})
		delete(sent, k)
	}
	return taken
}

// heldOf lists, without forgetting, the held records whose alert key begins
// with prefix, with the end of the window that held each, parsed as takeHeld
// does: an end that does not parse is the zero time.
func heldOf(sent map[string]time.Time, prefix string) (found []held) {
	for k, at := range sent {
		if ch, alert, ok := strings.Cut(k, "|"); ok && strings.HasPrefix(ch, heldPrefix) && strings.HasPrefix(alert, prefix) {
			until, _ := time.Parse(time.RFC3339, strings.TrimPrefix(ch, heldPrefix))
			found = append(found, held{alertKey: alert, at: at, until: until})
		}
	}
	return found
}

// gatewayName names the Gateway among the held conditions, and
// gatewayHeldPrefix begins its held record's alert key (gatewayHeldKey): the
// Gateway is held by the same record as a unit, in the unit-failure record.
const (
	gatewayName       = "IB Gateway"
	gatewayHeldPrefix = "gateway-out:"
)

func gatewayHeldKey(host string) string { return gatewayHeldPrefix + host }

// A hold ends when a failure becomes capital-safety or at the first firing
// after the window closes. If it is still wrong it is paged by the ordinary path (the
// page is never gated by any of this bookkeeping). If it recovered, its hold is
// forgotten and the firing says so in one output line, which the owner reads in
// the reporter's journal (docs/manual/alerts-and-dashboard.md, "Maintenance
// windows"). A unit's failed run is also marked handled (handleRuns) so a late
// repeat of it pages no one; the Gateway keeps nothing but the line. The line
// is informational and best effort: if recording the hold failed, or the output
// cannot be written, the line is lost, and that never affects a page.

// recoveredLine is that output line for name, held by the window ending at
// until.
func recoveredLine(name string, until time.Time) string {
	return "held during maintenance and recovered: " + name + " (" + until.UTC().Format(time.RFC3339) + ")"
}
