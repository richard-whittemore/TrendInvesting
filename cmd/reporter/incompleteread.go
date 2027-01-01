package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// incompleteReadAlerts reads the adapter's incomplete-read episode record at
// path and returns the pages it calls for, and the key prefixes whose marks
// the firing forgets: the adapter writes the record as its hand-off and the
// reporter owns delivery, paging under its own once-per-key de-dup and
// keeping the paged marks in its state file (ADR 0019, "Alerting"; ADR 0025,
// amended 2026-12-14, clarification 4). No record is no episode: the
// episode's marks are forgotten, so the next episode is a new incident.
//
// Fail closed: a missing record is no episode only in a folder that is there
// and is a folder, as the dashboard reads it (adapterReading). A missing or
// unreachable folder, or a record in another instance's folder, is a record
// that cannot be read: it is said once, never silence, and no mark is
// forgotten, so a fault never clears an open episode.
//
// instance is the account's instance name. Each adapter's record is in
// adapters/<instance> (deploy/systemd/ti-adapter@.service for the IRAs,
// deploy/systemd/ti-adapter-boost.service for Boost; the path
// deploy/systemd/ti-reporter@.service passes), so a record whose folder names
// another instance, or that is not under adapters/, is not read. Those checks
// read the path's words, so a path that is not already plain (filepath.Clean
// changes it: a "..", a ".", a doubled or trailing separator) is refused
// before them; otherwise the checks and the folder's stat would judge the
// cleaned folder while the read follows the path as given, and a missing
// record there would forget an open episode.
func incompleteReadAlerts(path, instance string, now time.Time) (alerts []report.Alert, forget []string) {
	unreadable := func(reason string) ([]report.Alert, []string) {
		return []report.Alert{report.IncompleteReadUnreadableAlert(instance, reason, now)}, nil
	}
	if filepath.Clean(path) != path {
		return unreadable("the incomplete-read record's path is not a plain path")
	}
	folder := filepath.Dir(path)
	if owner := filepath.Base(folder); owner != instance {
		return unreadable(fmt.Sprintf("the incomplete-read record belongs to %s, not %s", owner, instance))
	}
	if filepath.Base(filepath.Dir(folder)) != "adapters" {
		return unreadable("the incomplete-read record is not in the adapter's folder adapters/" + instance)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if info, statErr := os.Stat(folder); statErr != nil {
			return unreadable("the adapter's folder cannot be read: " + withoutPath(statErr).Error())
		} else if !info.IsDir() {
			return unreadable("the adapter's folder cannot be read: not a directory")
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil, []string{report.IncompleteReadKeyPrefix(instance), report.IncompleteReadUnreadableKeyPrefix(instance)}
		}
		return unreadable(withoutPath(err).Error())
	}
	alerts, err = report.IncompleteReadAlerts(instance, raw, now)
	if err != nil {
		return unreadable(err.Error())
	}
	return alerts, []string{report.IncompleteReadUnreadableKeyPrefix(instance)}
}
