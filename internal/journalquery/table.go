package journalquery

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Table is the answer to a query: named columns and string cells, already
// formatted, so every output form prints the same figures.
type Table struct {
	Columns []string
	Rows    [][]string
}

// addWithheld builds a row from positions and a fixed verdict only. Never
// pass recorded text as the verdict (docs/manual/journal-query.md, "Refused reports").
func (t *Table) addWithheld(it item, column, verdict string) {
	row := make([]string, len(t.Columns))
	for i, name := range t.Columns {
		switch name {
		case "journal":
			row[i] = fmt.Sprintf("%s:line %d", it.journal, it.line)
		case "seq":
			row[i] = strconv.FormatUint(it.seq, 10)
		case column:
			row[i] = verdict
		default:
			row[i] = withheld
		}
	}
	t.Rows = append(t.Rows, row)
}

// textRow escapes controls and literal backslashes before alignment so only
// the table can start a column or row (docs/manual/journal-query.md, "Running it").
func textRow(row []string) []string {
	cells := make([]string, len(row))
	for i, cell := range row {
		// Keep printable quotes literal in the unquoted table.
		quoted := strconv.Quote(cell)
		cells[i] = strings.ReplaceAll(quoted[1:len(quoted)-1], `\"`, `"`)
	}
	return cells
}

// maxTextWidth limits how many escaped runes a cell contributes to alignment.
// Longer values overflow intact (docs/manual/journal-query.md, "Running it").
const maxTextWidth = 64

// WriteText prints the header and rows with two spaces between columns
// (docs/manual/journal-query.md, "Running it").
func (t Table) WriteText(w io.Writer) error {
	rows := append([][]string{t.Columns}, t.Rows...)
	var widths []int
	for r, row := range rows {
		rows[r] = textRow(row)
		for c := 0; c+1 < len(row); c++ {
			if c == len(widths) {
				widths = append(widths, 0)
			}
			widths[c] = max(widths[c], min(maxTextWidth, utf8.RuneCountInString(rows[r][c])))
		}
	}

	// The table is composed in memory, where a write cannot fail, and handed
	// to w in one call, so a failing w is reported once and never half-written.
	var b bytes.Buffer
	for _, row := range rows {
		for c, cell := range row {
			if c == len(row)-1 {
				b.WriteString(cell)
			} else {
				_, _ = fmt.Fprintf(&b, "%-*s  ", widths[c], cell)
			}
		}
		b.WriteByte('\n')
	}
	_, err := w.Write(b.Bytes())
	return err
}

// Output forms a table can be written in.
const (
	FormatText = "text"
	FormatCSV  = "csv"
	FormatJSON = "json"
)

// ValidFormat reports whether format names an output form.
func ValidFormat(format string) bool {
	return format == FormatText || format == FormatCSV || format == FormatJSON
}

// Write prints the table in format.
func (t Table) Write(w io.Writer, format string) error {
	switch format {
	case FormatText:
		return t.WriteText(w)
	case FormatCSV:
		return t.writeCSV(w)
	case FormatJSON:
		return t.writeJSON(w)
	}
	return fmt.Errorf("format %q is not %s, %s or %s", format, FormatText, FormatCSV, FormatJSON)
}

func (t Table) writeCSV(w io.Writer) error {
	var b bytes.Buffer
	cw := csv.NewWriter(&b)
	_ = cw.Write(t.Columns) // writes to a bytes.Buffer cannot fail
	_ = cw.WriteAll(t.Rows)
	_, err := w.Write(b.Bytes())
	return err
}

// writeJSON prints an array of objects, one per row, with keys in column
// order and the original cell values (docs/manual/journal-query.md, "Running it").
func (t Table) writeJSON(w io.Writer) error {
	var b bytes.Buffer
	b.WriteByte('[')
	for r, row := range t.Rows {
		if r > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('{')
		for c, cell := range row {
			if c > 0 {
				b.WriteByte(',')
			}
			key, _ := json.Marshal(t.Columns[c]) // a string always marshals
			value, _ := json.Marshal(cell)
			b.Write(key)
			b.WriteByte(':')
			b.Write(value)
		}
		b.WriteByte('}')
	}
	b.WriteString("]\n")
	_, err := w.Write(b.Bytes())
	return err
}
