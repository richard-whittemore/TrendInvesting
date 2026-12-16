package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAConfigurationFileTheEngineRefusesIsNamedInItsError pins the words an
// operator reads when the engine refuses its configuration file at start.
func TestAConfigurationFileTheEngineRefusesIsNamedInItsError(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/etc/engines/boost.config")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "boost.config")
	for name, c := range map[string]struct{ old, with, want string }{
		"unknown field": {`"mode"`, `"surprise": 1, "mode"`,
			"engine: decode the target-weight configuration in " + path + `: json: unknown field "surprise"`},
		"invalid": {`"price_band": 0.05`, `"price_band": 0`,
			"engine: the configuration in " + path + " is invalid: invalid target-weight configuration payload: "},
		"trailing data": {"{", "{} {", "engine: decode the configuration in " + path + ": invalid character '{' after top-level value"},
	} {
		if err := os.WriteFile(path, []byte(strings.Replace(string(raw), c.old, c.with, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := compose(path, "test", time.Now().UTC()); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %v\nwant %s", name, err, c.want)
		}
	}
}
