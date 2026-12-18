// Package alertalias reads the reporter's local key to phone alias mapping
// for both commands (docs/manual/operator.md, "Acknowledging an alert").
package alertalias

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
)

const Prefix = "ack:"

var valid = regexp.MustCompile(`^ack:[0-9a-f]{32}$`)

func Path(state string) string { return state + ".aliases.json" }

// Load accepts only an unambiguous mapping of local keys to random aliases
// (ADR 0028, manual "Repeated until you acknowledge it"). Never copy arbitrary
// state file text onto a phone or reset an unreadable mapping.
func Load(state string) (map[string]string, error) {
	raw, err := os.ReadFile(Path(state))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var aliases map[string]string
	if err := json.Unmarshal(raw, &aliases); err != nil || aliases == nil {
		return nil, errors.New("unreadable alert aliases")
	}
	seen := make(map[string]bool, len(aliases))
	for key, alias := range aliases {
		if key == "" || strings.HasPrefix(key, Prefix) || !valid.MatchString(alias) || seen[alias] {
			return nil, errors.New("invalid or ambiguous alert aliases")
		}
		seen[alias] = true
	}
	return aliases, nil
}
