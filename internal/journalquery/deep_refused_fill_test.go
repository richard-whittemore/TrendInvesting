package journalquery_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// deepFill is a synthetic target-weight fill, at the given schema version,
// whose payload nests to exactly depth levels: its own object, then an
// ignored extension of depth-1 arrays. It is the fill a run stops on when
// its payload is nested deeper than event.LivePayloadKeyDepth, which the
// end-of-run journal still holds with its refusal mark (ADR 0027, "How it is
// read"; docs/manual/engine.md, "An input that repeats a key").
func deepFill(t *testing.T, schema uint32, depth int, when time.Time) (fill rec, payload json.RawMessage) {
	t.Helper()
	body, err := json.Marshal(event.TargetWeightFillPayload{
		AccountID: "I", ClientOrderID: "c-deep", FillID: "deep", InstrumentID: "AAA", Side: "buy", Quantity: 3, Price: 2, FilledAt: when,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(string(body[:len(body)-1]) + `,"x":` + strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1) + `}`)
	return rec{journal.KindInput, event.FillEventType, schema, when, raw}, raw
}

// A run stopped on a fill nested one level past event.LivePayloadKeyDepth
// leaves an end-of-run journal holding that fill and its refusal mark. The
// journal reads back, and the fill is shown only as refused and is in no
// figure: the engine counted nothing from it (ADR 0027; docs/manual/engine.md,
// "A venue report the engine refuses"; docs/manual/journal-query.md,
// "Refused reports").
func TestAJournalledFillPastTheLiveDepthIsShownRefusedAndNeverCounted(t *testing.T) {
	d := at(time.March, 2)
	fill, raw := deepFill(t, event.FillTargetWeightVersion, event.LivePayloadKeyDepth+1, d)
	data := buildVersion(t, markVersion,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		fill, markOf("e2", event.FillEventType))
	_, records, err := journal.Read(bytes.NewReader(data))
	if err != nil || len(records) != 3 || !bytes.Equal(records[1].Envelope.Payload, raw) {
		t.Fatalf("the fixture journal reads back as %d records (%v), want the deep fill's bytes whole at record 2", len(records), err)
	}
	js := []journalquery.Journal{load(t, "journal", data)}
	fills, err := journalquery.Fills(js, journalquery.Filter{})
	if err != nil || len(fills.Rows) != 1 || cell(fills, 0, "seq") != "2" || cell(fills, 0, "engine") != "refused" {
		t.Fatalf("fills = %v %v, want only the deep fill, shown as refused", fills.Rows, err)
	}
	// A marked file withholds its totals whether or not the fill is counted;
	// the positions check is what shows the refused fill moved nothing.
	requireWithheldTotals(t, js, journalquery.Filter{})
	positions, err := journalquery.Positions(js, journalquery.Filter{})
	if err != nil || len(positions.Rows) != 0 {
		t.Errorf("positions = %v %v, want no position from the refused fill", positions.Rows, err)
	}
}

// The same journal with the deep fill at a schema version this build does not
// read still loads, but a marked file names only a line: Fills returns no row
// and the fixed withheld diagnostic, never the schema detail or a payload
// byte (docs/manual/journal-query.md, "Refused reports"; fail closed,
// AGENTS.md).
func TestAJournalledFillPastTheLiveDepthAtAnUnreadSchemaIsWithheld(t *testing.T) {
	d := at(time.March, 2)
	fill, _ := deepFill(t, 99, event.LivePayloadKeyDepth+1, d)
	data := buildVersion(t, markVersion,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		fill, markOf("e2", event.FillEventType))
	js := []journalquery.Journal{load(t, "journal", data)}
	fills, err := journalquery.Fills(js, journalquery.Filter{})
	if err == nil || len(fills.Rows) != 0 {
		t.Fatalf("fills = %v %v, want no row and an error", fills.Rows, err)
	}
	const want = "journal: line 3: invalid record payload (withheld)"
	if err.Error() != want {
		t.Errorf("fills error = %q, want %q", err, want)
	}
	for _, leaked := range []string{"99", "schema", "c-deep", "AAA", "[["} {
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("fills error %q discloses %q, want only the line and the withheld diagnostic", err, leaked)
		}
	}
}

// Two levels past event.LivePayloadKeyDepth no journal is written: the
// record's encoder refuses it for its depth, where the same journal one level
// shallower is written. A journal holding such a record anyway, its line
// nested past the 10000 levels a reader decodes, is refused on read at that
// line for its depth, so no fill is read or counted from it (ADR 0027, "How
// it is read"; fail closed, AGENTS.md).
func TestAJournalledFillTwoLevelsPastTheLiveDepthIsRefusedOnRead(t *testing.T) {
	d := at(time.March, 2)
	snapshot := cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10})
	tooDeep, _ := deepFill(t, event.FillTargetWeightVersion, event.LivePayloadKeyDepth+2, d)
	fill, _ := deepFill(t, event.FillTargetWeightVersion, event.LivePayloadKeyDepth+1, d)
	header := journal.NewHeader("h", markVersion, at(time.January, 1), d)
	var discard bytes.Buffer
	if err := journal.Write(&discard, header, fixtureEntries(t, markVersion, []rec{snapshot, fill})); err != nil {
		t.Fatalf("journal.Write refused the fill one level past the live depth: %v, want it written", err)
	}
	discard.Reset()
	if err := journal.Write(&discard, header, fixtureEntries(t, markVersion, []rec{snapshot, tooDeep})); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("journal.Write = %v, want the record nested two levels past the live depth refused for its depth", err)
	}
	// The written journal one level shallower, given one more level in place.
	data := buildVersion(t, markVersion, snapshot, fill, markOf("e2", event.FillEventType))
	extension := `"x":` + strings.Repeat("[", event.LivePayloadKeyDepth)
	if bytes.Count(data, []byte(extension)) != 1 {
		t.Fatalf("the fixture journal holds the deep extension %d times, want once", bytes.Count(data, []byte(extension)))
	}
	data = bytes.Replace(data, []byte(extension), []byte(extension+"["), 1)
	data = bytes.Replace(data, []byte(strings.Repeat("]", event.LivePayloadKeyDepth)), []byte(strings.Repeat("]", event.LivePayloadKeyDepth+1)), 1)
	const want = "journal: decode the record on line 3: "
	if _, _, err := journal.Read(bytes.NewReader(data)); err == nil || !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), "depth") {
		t.Errorf("journal.Read = %v, want the record on line 3 refused for its depth", err)
	}
}
