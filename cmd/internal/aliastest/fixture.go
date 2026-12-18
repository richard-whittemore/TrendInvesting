// Package aliastest creates reporter state fixtures (manual "Acknowledging an alert").
package aliastest

import (
	"os"
	"testing"
)

// Write sets the exact mode required by both readers regardless of umask
// (manual "Acknowledging an alert").
func Write(t testing.TB, path, raw string) {
	t.Helper()
	WriteMode(t, path, raw, 0o640)
}

// WriteMode also allows testing modes the operator must reject (manual "Acknowledging an alert").
func WriteMode(t testing.TB, path, raw string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
