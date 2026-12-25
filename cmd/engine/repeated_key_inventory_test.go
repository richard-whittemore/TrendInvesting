package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A -log that already exists and repeats a key is refused as evidence a
// person decides on: the refusal names the repeated key and never advises
// passing the log to -resume or setting it aside (ADR 0027, "How it is
// read"; docs/runbooks/durable-log.md, "A log that repeats a key").
func TestAnExistingLogThatRepeatsAKeyIsNeverOfferedToResume(t *testing.T) {
	source := t.TempDir()
	full, _ := firstBoostRun(t, source)
	dir := t.TempDir()
	planted := plantRepeat(t, full.logPath, dir, "run-1.log", time.Now())
	quarantine := filepath.Join(dir, quarantineFolder)
	for name, refuse := range map[string]func(string) error{
		"existingLogError": existingLogError,
		"admitBoostStart":  admitBoostStart,
		"createLogFile": func(path string) error {
			file, err := createLogFile(path)
			if file != nil {
				_ = file.Close()
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := refuse(planted)
			wantStopForAPerson(t, err, quarantine)
			if text := err.Error(); strings.Contains(text, "-resume") {
				t.Errorf("the refusal advises -resume over a log that repeats a key: %s", text)
			}
		})
	}
}
