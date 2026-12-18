package alertalias

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/cmd/internal/aliastest"
)

func TestAliasLinksAreNeverAbsentOrTrusted(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	target := filepath.Join(dir, "target")
	if err := os.Symlink(target, Path(state)); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(state); err == nil {
		t.Error("dangling link treated as a missing mapping")
	}
	aliastest.Write(t, target, "{}")
	if _, err := Load(state); err == nil {
		t.Error("followed alias symlink")
	}
}

func TestInvalidAliasObjects(t *testing.T) {
	x := string(Bind("a", [16]byte{1}))
	for raw, want := range map[string]string{
		"null": "expected an alert alias object", "[]": "expected an alert alias object",
		"{": "unreadable alert aliases", "{}{}": "unreadable alert aliases", "{} trailing": "unreadable alert aliases",
		`{"a":null}`: "invalid alert alias binding", `{"a":1}`: "invalid alert alias binding",
		`{"a":"ack:00000000000000000000000000000001"}`: "invalid alert alias binding",
		`{"a":"` + x + `","b":"` + x + `"}`:            "invalid alert alias binding",
		`{"a":"` + x + `"`:                             "unreadable alert aliases", `{"\u0000":"` + x + `"}`: "invalid or duplicate alert key",
	} {
		state := filepath.Join(t.TempDir(), "state")
		aliastest.Write(t, Path(state), raw)
		if _, err := Load(state); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("load %q: got %v, want %q", raw, err, want)
		}
	}
}

func TestAliasPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o644, 0o660} {
		state := filepath.Join(t.TempDir(), "state")
		aliastest.WriteMode(t, Path(state), "{}", mode)
		if _, err := Load(state); err == nil {
			t.Errorf("trusted mode %o", mode)
		}
	}
}
