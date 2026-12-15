package main

import (
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// incompleteReadAlerts reads the adapter's incomplete-read episode record at
// path and returns the pages it calls for, and the key prefixes whose marks
// the firing forgets: the adapter writes the record as its hand-off and the
// reporter owns delivery, paging under its own once-per-key de-dup and
// keeping the paged marks in its state file (ADR 0019, "Alerting"; ADR 0025,
// amended 2026-12-14, clarification 4). No record is no episode: the
// episode's marks are forgotten, so the next episode is a new incident. A
// record that is there but cannot be read is said once, never silence.
func incompleteReadAlerts(path, instance string, now time.Time) (alerts []report.Alert, forget []string) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, []string{report.IncompleteReadKeyPrefix(instance), report.IncompleteReadUnreadableKeyPrefix(instance)}
	}
	if err == nil {
		alerts, err = report.IncompleteReadAlerts(instance, raw, now)
		if err == nil {
			return alerts, []string{report.IncompleteReadUnreadableKeyPrefix(instance)}
		}
	} else {
		err = withoutPath(err)
	}
	return []report.Alert{report.IncompleteReadUnreadableAlert(instance, err.Error(), now)}, nil
}
