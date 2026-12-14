// Package accountidtest holds the shared table of account-number masking for
// tests: the Go tests of internal/accountid, internal/report and
// internal/shadow and the adapter's Python tests read the same rows. No
// production code imports it.
package accountidtest

import (
	_ "embed" // the shared table ships inside the package
	"encoding/json"
	"errors"
	"fmt"
)

// Case is one row of the shared masking table: the text in, the text out
// with every account number replaced by "<account>", and the account numbers
// it holds.
type Case struct {
	In  string   `json:"in"`
	Out string   `json:"out"`
	IDs []string `json:"ids"`
}

// casesJSON is the shared masking table. Each masker has its own pattern
// (internal/accountid in Go, adapter/ibkr/masking.py in Python); the tests of
// both read this one file, so a row that one side masks differently fails
// there (docs/live-trading/lessons-2026-10.md L12; ADR 0028).
//
//go:embed accounts.json
var casesJSON []byte

// Cases returns the shared masking table's rows, never an empty table.
func Cases() ([]Case, error) { return decodeCases(casesJSON) }

// decodeCases reads a masking table's rows from raw and refuses a table that
// holds none.
func decodeCases(raw []byte) ([]Case, error) {
	var table struct {
		Cases []Case `json:"cases"`
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		return nil, fmt.Errorf("decode the shared account table: %w", err)
	}
	if len(table.Cases) == 0 {
		return nil, errors.New("the shared account table holds no case")
	}
	return table.Cases, nil
}
