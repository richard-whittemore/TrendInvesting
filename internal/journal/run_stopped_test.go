package journal_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// stopPayloadJSON is a valid event.AdapterRunStoppedPayload, encoded for a
// hand-built record.
func stopPayloadJSON(t *testing.T) []byte {
	t.Helper()
	encoded, err := json.Marshal(event.AdapterRunStoppedPayload{
		Reason: event.AdapterRunStoppedReasonDelisted, InstrumentID: "AAPL", Detail: "LEAN reports AAPL DELISTED",
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// verifyRecords writes kinds/types as a valid, chained journal (mirroring
// TestVerificationCompleteUsesFinalInput) and returns what Verify reports.
func verifyRecords(t *testing.T, kinds, types []string, payloads map[int][]byte) journal.Verification {
	t.Helper()
	header := journal.NewHeader(testConfigurationHash, testStrategyVersion, at(1), at(1))
	chain := journal.NewChain(header)
	var records []journal.Record
	for i, kind := range kinds {
		envelope := testEnvelope(uint64(i + 1))
		envelope.Type = types[i]
		if raw, ok := payloads[i]; ok {
			envelope.Payload = raw
			envelope.PayloadHash = event.HashPayload(raw)
		} else if envelope.Type == event.RunCompletedEventType {
			envelope.Payload = []byte(`{}`)
			envelope.PayloadHash = event.HashPayload(envelope.Payload)
		}
		records = append(records, journal.Record{
			Sequence: uint64(i + 1), Kind: kind, Envelope: envelope, RecordHash: chain.Next(kind, envelope),
		})
	}
	got, err := journal.Verify(bytes.NewReader(writeVerbatim(t, header, records)))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestVerificationStoppedNamesTheReasonAndInstrument is the claim on
// journal.Verify: a run an adapter deliberately stopped is reported as such,
// with the reason and instrument its own payload named, not merely as
// "complete" like a run that reached its last bar.
func TestVerificationStoppedNamesTheReasonAndInstrument(t *testing.T) {
	t.Parallel()

	got := verifyRecords(t,
		[]string{journal.KindInput, journal.KindInput},
		[]string{event.AdapterRunStoppedEventType, event.RunCompletedEventType},
		map[int][]byte{0: stopPayloadJSON(t)})

	if !got.Stopped {
		t.Fatal("Stopped = false, want true")
	}
	if got.StopReason != event.AdapterRunStoppedReasonDelisted {
		t.Errorf("StopReason = %q, want %q", got.StopReason, event.AdapterRunStoppedReasonDelisted)
	}
	if got.StopInstrumentID != "AAPL" {
		t.Errorf("StopInstrumentID = %q, want %q", got.StopInstrumentID, "AAPL")
	}
	if !got.Complete {
		t.Error("Complete = false, want true: the stop is followed by replay.run.completed")
	}
}

// TestVerificationNotStoppedWithNoAdapterRunStoppedInput: the ordinary path
// — a run that simply reached its last bar — reports Stopped false and
// leaves the reason/instrument fields empty.
func TestVerificationNotStoppedWithNoAdapterRunStoppedInput(t *testing.T) {
	t.Parallel()

	got := verifyRecords(t,
		[]string{journal.KindInput},
		[]string{event.RunCompletedEventType},
		nil)

	if got.Stopped {
		t.Fatal("Stopped = true, want false")
	}
	if got.StopReason != "" || got.StopInstrumentID != "" {
		t.Errorf("StopReason/StopInstrumentID = %q/%q, want both empty", got.StopReason, got.StopInstrumentID)
	}
	if !got.Complete {
		t.Error("Complete = false, want true")
	}
}

// TestVerifyRejectsAnUndecodableAdapterRunStoppedPayload: Verify decodes the
// stop's own payload to report StopReason/StopInstrumentID, and fails closed
// rather than silently reporting a stop with no figures when that payload
// cannot be decoded.
func TestVerifyRejectsAnUndecodableAdapterRunStoppedPayload(t *testing.T) {
	t.Parallel()

	header := journal.NewHeader(testConfigurationHash, testStrategyVersion, at(1), at(1))
	chain := journal.NewChain(header)
	envelope := testEnvelope(1)
	envelope.Type = event.AdapterRunStoppedEventType
	envelope.Payload = []byte(`[]`)
	envelope.PayloadHash = event.HashPayload(envelope.Payload)
	records := []journal.Record{
		{Sequence: 1, Kind: journal.KindInput, Envelope: envelope, RecordHash: chain.Next(journal.KindInput, envelope)},
	}

	_, err := journal.Verify(bytes.NewReader(writeVerbatim(t, header, records)))
	if err == nil {
		t.Fatal("Verify() error = nil, want a refusal")
	}
	if !strings.Contains(err.Error(), "decode adapter run stopped payload") {
		t.Fatalf("Verify() error = %v, want it to name the decode failure", err)
	}
}

// TestVerifyRejectsAStopTheDomainContractRefuses: a well-chained record is
// not evidence of a stop unless its payload satisfies the stop's own
// contract (event.AdapterRunStoppedPayload.Validate) at the schema version
// this build reads (ADR 0015). Otherwise -verify would report a "verified"
// stop with no reason or instrument, one the reducer itself rejects.
func TestVerifyRejectsAStopTheDomainContractRefuses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		payload       []byte
		schemaVersion uint32
		want          string
	}{
		{"empty payload", []byte(`{}`), event.AdapterRunStoppedSchemaVersion, "adapter run stopped"},
		{"unknown reason", []byte(`{"reason":"bored","instrument_id":"AAPL","detail":"x"}`), event.AdapterRunStoppedSchemaVersion, "adapter run stopped"},
		{"newer schema", stopPayloadJSON(t), event.AdapterRunStoppedSchemaVersion + 1, "schema version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			header := journal.NewHeader(testConfigurationHash, testStrategyVersion, at(1), at(1))
			chain := journal.NewChain(header)
			envelope := testEnvelope(1)
			envelope.Type = event.AdapterRunStoppedEventType
			envelope.SchemaVersion = tc.schemaVersion
			envelope.Payload = tc.payload
			envelope.PayloadHash = event.HashPayload(envelope.Payload)
			records := []journal.Record{
				{Sequence: 1, Kind: journal.KindInput, Envelope: envelope, RecordHash: chain.Next(journal.KindInput, envelope)},
			}
			_, err := journal.Verify(bytes.NewReader(writeVerbatim(t, header, records)))
			if err == nil {
				t.Fatal("Verify() error = nil, want a refusal")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Verify() error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestVerifyReportsAnInputAfterAStopAsAFailedRun holds Verify to the
// retired Turtle reducer's ordering rule (ADR 0029): once an adapter has
// deliberately stopped a run (ADR 0012), only replay.run.completed may
// follow it. The recorder journalled an input the reducer refused, as evidence of the failed run, so
// Verify must verify that journal, name the offending input, and never call
// the run Complete, even if a completion follows.
func TestVerifyReportsAnInputAfterAStopAsAFailedRun(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		types []string
		want  string
	}{
		{"an ordinary input, then completion", []string{event.AdapterRunStoppedEventType, "test.event", event.RunCompletedEventType}, "test.event"},
		{"a second stop", []string{event.AdapterRunStoppedEventType, event.AdapterRunStoppedEventType}, event.AdapterRunStoppedEventType},
		{"an ordinary input, last", []string{event.AdapterRunStoppedEventType, "test.event"}, "test.event"},
		{"a second completion", []string{event.AdapterRunStoppedEventType, event.RunCompletedEventType, event.RunCompletedEventType}, event.RunCompletedEventType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			kinds := make([]string, len(tc.types))
			payloads := map[int][]byte{}
			for i, typ := range tc.types {
				kinds[i] = journal.KindInput
				if typ == event.AdapterRunStoppedEventType {
					payloads[i] = stopPayloadJSON(t)
				}
			}
			got := verifyRecords(t, kinds, tc.types, payloads)
			if !got.Stopped {
				t.Error("Stopped = false, want true")
			}
			if got.InputAfterStop != tc.want {
				t.Errorf("InputAfterStop = %q, want %q", got.InputAfterStop, tc.want)
			}
			if got.Complete {
				t.Error("Complete = true, want false: an input after a stop means the run failed")
			}
		})
	}
}

// TestVerifyKeepsTheAcceptedStopWhenARefusedStopFollows: a second stop is an
// input the reducer refused, so it is reported as the input after the stop,
// even with a payload the stop's contract rejects. It is never validated as
// stop evidence and never replaces the accepted stop's reason or instrument.
func TestVerifyKeepsTheAcceptedStopWhenARefusedStopFollows(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		second []byte
	}{
		{"a valid second stop naming another instrument", []byte(`{"reason":"delisted","instrument_id":"MSFT","detail":"later"}`)},
		{"an invalid second stop", []byte(`{}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := verifyRecords(t,
				[]string{journal.KindInput, journal.KindInput},
				[]string{event.AdapterRunStoppedEventType, event.AdapterRunStoppedEventType},
				map[int][]byte{0: stopPayloadJSON(t), 1: tc.second})
			if got.StopInstrumentID != "AAPL" || got.StopReason != event.AdapterRunStoppedReasonDelisted {
				t.Errorf("stop = %q %q, want the accepted first stop, delisted AAPL", got.StopReason, got.StopInstrumentID)
			}
			if got.InputAfterStop != event.AdapterRunStoppedEventType || got.Complete {
				t.Errorf("InputAfterStop = %q, Complete = %v; want the second stop reported and the run not complete", got.InputAfterStop, got.Complete)
			}
		})
	}
}
