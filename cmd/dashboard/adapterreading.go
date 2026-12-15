package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// adapterReading is the card's line on the adapter's incomplete-read episode
// record at path, read afresh on each request and never written: the wait
// while an episode is open, "adapter reading state unknown" and the cause
// when the record cannot be trusted, and "" when no episode is open or no
// path is given (ADR 0025, amended 2026-12-14; docs/manual/ibkr-adapter.md,
// "A reading of positions or cash that stays incomplete").
//
// The adapter removes the record when a read completes and writes none at a
// start, so a missing record is no episode, as the reporter takes it
// (ADR 0019, "Alerting"), but only in a folder that is there: a missing
// folder is a fault. The dashboard does not know whether the adapter runs,
// so it shows the record's state either way and hides no fault.
//
// instance is the account's instance name. Each adapter's record is in
// adapters/<instance> (deploy/systemd/ti-adapter@.service), so a record whose
// folder names another instance is not read, as a ledger's is not
// (report.LoadCashLedgerFor).
func adapterReading(path, instance string, logs *logCache) string {
	if path == "" {
		return ""
	}
	if owner := filepath.Base(filepath.Dir(path)); instance != "" && owner != instance {
		return fmt.Sprintf("adapter reading state unknown (the incomplete-read record belongs to %s, not %s)", owner, instance)
	}
	raw, err := logs.readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := logs.stat(filepath.Dir(path)); err != nil {
			return readingUnknown("the adapter's folder cannot be read", err)
		}
		return ""
	}
	if err != nil {
		return readingUnknown("the incomplete-read record cannot be read", err)
	}
	line, err := report.IncompleteReadWaiting(raw)
	if err != nil {
		return fmt.Sprintf("adapter reading state unknown (%v)", err)
	}
	return line
}

// readingUnknown says what could not be read and why, without the server's
// path, which a reader of the page is not told.
func readingUnknown(what string, err error) string {
	var at *fs.PathError
	if errors.As(err, &at) {
		err = at.Err
	}
	return fmt.Sprintf("adapter reading state unknown (%s: %v)", what, err)
}
