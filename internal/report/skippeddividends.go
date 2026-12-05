package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"
)

// skippedDividendsVersion is the version of a line of the data job's skip
// file (adapter/marketdata/tidata.py, SKIPPED_DIVIDENDS_VERSION). A line of
// any other version is not guessed at: the file is reported unreadable.
const skippedDividendsVersion = 1

// SkippedDividend is one dividend the data job left out of an IRA's stream
// for want of an exchange rate: the ticker, its ex-date, the dividend's
// currency ("" when the record names none) and why no rate was usable
// (docs/manual/alerts-and-dashboard.md, "Dividends skipped for want of an
// exchange rate").
type SkippedDividend struct {
	Ticker   string
	ExDate   string
	Currency string
	Reason   string
	// AsOf is the session of the stream whose firing found the skip, so a
	// list the data job has stopped refreshing is visibly dated.
	AsOf string
}

// LoadSkippedDividends reads the data job's skip file at path ("" for none).
// A missing file means the newest run skipped nothing, and gives no items and
// no note; a file that cannot be read, or holds a line that is not version
// 1, gives a note instead, never an empty list, so an unreadable record is
// never taken for no skips (AGENTS.md rule 5). Every line must name the same
// session as its as-of date, since the card dates the list by it: an undated,
// misdated or mixed list is reported unreadable rather than shown undated.
func LoadSkippedDividends(path string, readFile func(string) ([]byte, error)) (items []SkippedDividend, note string) {
	if path == "" {
		return nil, ""
	}
	raw, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ""
	}
	if err != nil {
		return nil, fmt.Sprintf("the skip record cannot be read: %v", withoutPath(err))
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec struct {
			Version  *int    `json:"skipped_dividend_version"`
			Ticker   string  `json:"ticker"`
			ExDate   string  `json:"ex_date"`
			Currency *string `json:"currency"`
			Reason   string  `json:"reason"`
			AsOf     string  `json:"as_of"`
		}
		if json.Unmarshal(line, &rec) != nil || rec.Version == nil || *rec.Version != skippedDividendsVersion || rec.Ticker == "" || rec.ExDate == "" {
			return nil, "the skip record cannot be read: a line is not a version 1 skipped dividend, so some skips may not be shown"
		}
		if _, err := time.Parse(time.DateOnly, rec.AsOf); err != nil || (len(items) > 0 && rec.AsOf != items[0].AsOf) {
			return nil, "the skip record cannot be read: its lines do not all name one session as their date, so the list cannot be dated"
		}
		item := SkippedDividend{Ticker: rec.Ticker, ExDate: rec.ExDate, Reason: rec.Reason, AsOf: rec.AsOf}
		if rec.Currency != nil {
			item.Currency = *rec.Currency
		}
		items = append(items, item)
	}
	return items, ""
}
