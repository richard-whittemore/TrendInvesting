package alertalias

import (
	"os"
	"path/filepath"
	"testing"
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
	if err := os.WriteFile(target, []byte("{}"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(state); err == nil {
		t.Error("followed alias symlink")
	}
}

func TestInvalidAliasObjects(t *testing.T) {
	const x = "ack:00000000000000000000000000000001"
	for _, raw := range []string{
		"null", "[]", "{", "{}{}", "{} trailing", `{"a":null}`, `{"a":1}`,
		`{"a":"` + x + `","b":"` + x + `"}`, `{"a":"` + x + `"`, `{"\u0000":"` + x + `"}`,
	} {
		state := filepath.Join(t.TempDir(), "state")
		if err := os.WriteFile(Path(state), []byte(raw), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(state); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestAliasPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o644, 0o660} {
		state := filepath.Join(t.TempDir(), "state")
		if err := os.WriteFile(Path(state), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(Path(state), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(state); err == nil {
			t.Errorf("trusted mode %o", mode)
		}
	}
}
