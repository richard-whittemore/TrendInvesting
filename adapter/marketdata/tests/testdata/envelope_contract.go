// Command envelope_contract checks the market-data encoder's output against
// the Go contracts the target-weight engines read (ADR 0015): Python tests
// feed the exact stream, one envelope per line, on stdin.
//
// Every envelope must pass Envelope.Validate, carry one of the six
// type/version pairs the encoder writes (kinds lists them: the full and
// compact streams' kinds and a retracted session), and decode into its
// payload with no unknown field (a misspelt key would otherwise decode as a
// zero value) and pass that payload's Validate. Sequences are contiguous
// and IDs unique, as a replay requires.
//
// By default any nonempty stream of those kinds passes, since the full,
// compact and daily streams each carry only some. With -require-all-kinds
// the stream must also carry every one of the six: the data job's designated
// contract test streams through it so that a stream which silently drops a
// kind fails.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

type validated interface{ Validate() error }

// kinds is the one table of the six type/version pairs the encoder writes and
// the payload each decodes into: payloadFor looks a pair up in it and
// -require-all-kinds checks the stream against it, so a kind added to one
// cannot be missing from the other.
var kinds = []struct {
	eventType string
	version   uint32
	payload   func() validated
}{
	{event.SessionCalendarEventType, event.SessionCalendarSchemaVersion, func() validated { return &event.SessionCalendarPayload{} }},
	{event.UniverseSnapshotEventType, event.UniverseSnapshotSchemaVersion, func() validated { return &event.UniverseSnapshotPayload{} }},
	{event.CompletedBarEventType, event.CompletedBarAdjustedVersion, func() validated { return &event.CompletedBarAdjustedPayload{} }},
	{event.SessionClosedEventType, event.SessionClosedSchemaVersion, func() validated { return &event.SessionClosedPayload{} }},
	{event.CloseHistoryEventType, event.CloseHistorySchemaVersion, func() validated { return &event.CloseHistoryPayload{} }},
	{event.SessionRetractedEventType, event.SessionRetractedSchemaVersion, func() validated { return &event.SessionRetractedPayload{} }},
}

func payloadFor(e event.Envelope) (validated, error) {
	for _, k := range kinds {
		if e.Type == k.eventType && e.SchemaVersion == k.version {
			return k.payload(), nil
		}
	}
	return nil, fmt.Errorf("unexpected type/schema %s/%d", e.Type, e.SchemaVersion)
}

func main() {
	requireAll := flag.Bool("require-all-kinds", false, "fail unless the stream carries all six kinds")
	flag.Parse()
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 1<<30)
	seen := map[string]bool{}
	carried := map[string]bool{}
	var last uint64
	n := 0
	for scanner.Scan() {
		n++
		var e event.Envelope
		must(n, json.Unmarshal(scanner.Bytes(), &e))
		must(n, e.Validate())
		if seen[e.ID] {
			must(n, fmt.Errorf("id %s repeated", e.ID))
		}
		seen[e.ID] = true
		if last != 0 && e.Sequence != last+1 {
			must(n, fmt.Errorf("sequence %d after %d", e.Sequence, last))
		}
		last = e.Sequence
		p, err := payloadFor(e)
		must(n, err)
		carried[e.Type] = true
		dec := json.NewDecoder(bytes.NewReader(e.Payload))
		dec.DisallowUnknownFields()
		must(n, dec.Decode(p))
		must(n, p.Validate())
	}
	must(n, scanner.Err())
	if n == 0 {
		must(n, fmt.Errorf("empty stream"))
	}
	if *requireAll {
		var missing []string
		for _, k := range kinds {
			if !carried[k.eventType] {
				missing = append(missing, k.eventType)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			must(n, fmt.Errorf("stream lacks kinds %v", missing))
		}
	}
	fmt.Printf("envelope_contract: %d envelopes valid\n", n)
}

func must(line int, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "line %d: %v\n", line, err)
		os.Exit(1)
	}
}
