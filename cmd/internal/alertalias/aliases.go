// Package alertalias reads the reporter's local key to phone alias mapping
// for both commands (docs/manual/operator.md, "Acknowledging an alert").
package alertalias

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Prefix identifies a phone alias (manual "Acknowledging an alert").
const Prefix = "ack:"

// MaxBytes bounds both reads and replacements (manual "The reporter's memory").
const MaxBytes = 4 << 20

// Mode gives the operator group read access only (manual "Acknowledging an alert").
const Mode os.FileMode = 0o640

var valid = regexp.MustCompile(`^ack:[0-9a-f]{32}$`)

// Path locates the instance's alias file beside its delivery state (manual "Acknowledging an alert").
func Path(state string) string { return state + ".aliases.json" }

// ValidKey rejects ambiguous or lossy local keys before reading or writing
// an alias (manual "Acknowledging an alert"). JSON decodes malformed UTF-8
// and unpaired surrogate escapes as the replacement character.
func ValidKey(key string) bool {
	return key != "" && !strings.HasPrefix(key, Prefix) && utf8.ValidString(key) &&
		!strings.ContainsAny(key, "\x00\r\n\uFFFD")
}

// Load accepts only an unambiguous mapping of local keys to random aliases
// (ADR 0028, manual "Repeated until you acknowledge it"). Never copy arbitrary
// state file text onto a phone or reset an unreadable mapping.
func Load(state string) (map[string]string, error) {
	f, err := os.OpenFile(Path(state), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode() != Mode || info.Size() > MaxBytes {
		return nil, errors.New("alert aliases must be a regular 0640 file within the size limit")
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxBytes || !json.Valid(raw) {
		return nil, errors.New("unreadable alert aliases")
	}
	// A map unmarshal would silently discard earlier members with the same
	// decoded name, making it possible to redirect their published aliases.
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return nil, errors.New("expected an alert alias object")
	}
	aliases := make(map[string]string)
	seen := make(map[string]bool)
	for d.More() {
		member, err := d.Token()
		key, ok := member.(string)
		if err != nil || !ok || !ValidKey(key) || aliases[key] != "" {
			return nil, errors.New("invalid or duplicate alert key")
		}
		var alias string
		if err := d.Decode(&alias); err != nil || !valid.MatchString(alias) || seen[alias] {
			return nil, errors.New("invalid or ambiguous alert aliases")
		}
		aliases[key] = alias
		seen[alias] = true
	}
	return aliases, nil
}
