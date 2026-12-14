package accountid

import (
	_ "embed" // the shared table ships inside the package
	"encoding/json"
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

// casesJSON is the shared masking table, which the adapter's Python tests
// read from the same file, so the Go and Python maskers agree by
// construction (docs/live-trading/lessons-2026-10.md L12).
//
//go:embed testdata/accounts.json
var casesJSON []byte

// Cases returns the shared masking table's rows, for the tests of every
// caller.
func Cases() ([]Case, error) { return decodeCases(casesJSON) }

// decodeCases reads a masking table's rows from raw.
func decodeCases(raw []byte) ([]Case, error) {
	var table struct {
		Cases []Case `json:"cases"`
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		return nil, fmt.Errorf("decode the shared account table: %w", err)
	}
	return table.Cases, nil
}
