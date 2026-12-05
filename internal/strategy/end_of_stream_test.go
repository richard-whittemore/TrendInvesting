package strategy_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/strategy"
)

// This file holds the end-of-stream's tests: a proposal still outstanding when the input
// stream ends reaches a terminal event like any other.
//
// The mechanism is an end-of-stream INPUT event (event.RunCompletedEventType),
// not a hook on replay.Handler, so the expiries it causes have a causing
// input like every other emission and a replay of the journal's input stream
// reproduces them unchanged.

// runCompletedEnvelope is the end-of-stream fact, as an input envelope.
func runCompletedEnvelope(t *testing.T, sequence uint64, at time.Time) event.Envelope {
	t.Helper()
	payload := mustMarshal(t, event.RunCompletedPayload{})
	return event.Envelope{
		ID:                "run-completed",
		Type:              event.RunCompletedEventType,
		SchemaVersion:     event.RunCompletedSchemaVersion,
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		EventTime:         at,
		RecordedAt:        at,
		Sequence:          sequence,
		Source:            "fixture",
		StrategyVersion:   testStrategyVersion,
		ConfigurationHash: testConfigurationHash,
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}
}

func (s *stream) endOfStream(at time.Time) *stream {
	s.seq++
	s.envelopes = append(s.envelopes, runCompletedEnvelope(s.t, s.seq, at))
	return s
}

// lastEmission is the final decision of a run, which is where an
// end-of-stream expiry must appear.
func lastEmission(t *testing.T, emitted []event.Envelope) event.Envelope {
	t.Helper()
	if len(emitted) == 0 {
		t.Fatal("the run emitted nothing at all")
	}
	return emitted[len(emitted)-1]
}

// TestAProposalOutstandingWhenTheStreamEndsReachesATerminalEvent covers all
// three kinds a run can end holding: an entry proposal from a breakout bar,
// an Add proposal from a rung reached on the last bar, and an exit proposal
// from an Exit Channel breach on the last bar.
func TestAProposalOutstandingWhenTheStreamEndsReachesATerminalEvent(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()

	tests := []struct {
		name        string
		build       func(t *testing.T) *stream
		completedAt time.Time
		wantKind    string
		wantRule    string
	}{
		{
			name:        "an entry proposal raised by the last bar",
			build:       func(t *testing.T) *stream { return newStream(t, cfg).bars(breakoutBars("AAPL")) },
			completedAt: day(56),
			wantKind:    event.ProposalKindEntry,
			wantRule:    event.RuleSignalExpiresWithItsBar,
		},
		{
			name: "an add proposal raised by the last bar",
			build: func(t *testing.T) *stream {
				return newStream(t, cfg).
					bars(breakoutBars("AAPL")).
					fill(openingFill("AAPL")).
					bar(addOpportunityBar("AAPL", day(57), 500))
			},
			completedAt: day(57),
			wantKind:    event.ProposalKindAdd,
			wantRule:    event.RuleAddProposalExpiresWithItsBar,
		},
		{
			name: "an exit proposal raised by the last bar",
			build: func(t *testing.T) *stream {
				return newStream(t, cfg).
					bars(breakoutBars("AAPL")).
					fill(openingFill("AAPL")).
					bar(postEntryBar("AAPL", day(57), 99))
			},
			completedAt: day(57),
			wantKind:    event.ProposalKindExit,
			wantRule:    event.RuleExitProposalExpiresWithItsBar,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// build takes THIS subtest's own *testing.T (the decision corpus's decision
			// corpus surfaced that this table used to close over the
			// parent's, so every row's stream carried the parent's
			// t.Name() and any assertion failure inside stream's own
			// t.Fatalf/t.Helper calls would have been attributed to the
			// parent rather than the failing row).
			emitted := tt.build(t).endOfStream(tt.completedAt).mustRun()

			final := lastEmission(t, emitted)
			if final.Type != event.ProposalExpiredEventType {
				t.Fatalf("the run's final emission is %s, want %s", final.Type, event.ProposalExpiredEventType)
			}
			expiry := decodeProposalExpired(t, final)
			if expiry.Kind != tt.wantKind {
				t.Errorf("Kind = %q, want %q", expiry.Kind, tt.wantKind)
			}
			if expiry.Reason != event.ExpiryReasonInputStreamEnded {
				t.Errorf("Reason = %q, want %q", expiry.Reason, event.ExpiryReasonInputStreamEnded)
			}
			if expiry.Rule != tt.wantRule {
				t.Errorf("Rule = %q, want %q", expiry.Rule, tt.wantRule)
			}
			if !expiry.ExpiredAt.Equal(tt.completedAt) {
				t.Errorf("ExpiredAt = %s, want the instant the stream ended (%s)", expiry.ExpiredAt, tt.completedAt)
			}
			if final.CausationID == "" {
				t.Error("the expiry names no causing input; an end-of-stream emission must be caused by the end-of-stream event")
			}
		})
	}
}

// TestAStreamThatEndsWithNothingOutstandingEmitsNoExpiry: the end-of-stream
// event is not an excuse to emit something. A run whose last bar resolved
// everything ends silently.
func TestAStreamThatEndsWithNothingOutstandingEmitsNoExpiry(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	before := newStream(t, cfg).bars(breakoutBars("AAPL")).bar(quietBar("AAPL")).mustRun()
	after := newStream(t, cfg).bars(breakoutBars("AAPL")).bar(quietBar("AAPL")).endOfStream(day(57)).mustRun()

	if len(after) != len(before) {
		t.Fatalf("the end-of-stream event added %d emission(s) to a run with nothing outstanding", len(after)-len(before))
	}
}

// TestEveryProposalInACompletedRunReachesExactlyOneTerminalEvent is the end-of-stream's
// own invariant, asserted directly over a run that ends holding a proposal.
func TestEveryProposalInACompletedRunReachesExactlyOneTerminalEvent(t *testing.T) {
	t.Parallel()

	emitted := newStream(t, validConfigurationPayload()).
		bars(breakoutBars("AAPL")).
		endOfStream(day(56)).
		mustRun()

	proposed := countFor(t, emitted, event.TradeProposalEventType, "AAPL")
	opened := countFor(t, emitted, event.CampaignOpenedEventType, "AAPL")
	expired := countFor(t, emitted, event.ProposalExpiredEventType, "AAPL")

	if proposed == 0 {
		t.Fatal("the fixture proposed nothing; it cannot show that every proposal is resolved")
	}
	if proposed != opened+expired {
		t.Fatalf("%d proposal(s) raised, but %d opened a Campaign and %d expired", proposed, opened, expired)
	}
}

// TestEndOfStreamExpiriesAreOrderedByInstrument: the reducer holds its
// instruments in a map, and a journal's decision order must not depend on Go's
// map iteration order (.greptile/rules.md: determinism).
func TestEndOfStreamExpiriesAreOrderedByInstrument(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	emitted := newStream(t, cfg).
		lockstep(breakoutBars("ZZZZ"), breakoutBars("AAAA")).
		endOfStream(day(56)).
		mustRun()

	var order []string
	for _, envelope := range emitted {
		if envelope.Type == event.ProposalExpiredEventType {
			order = append(order, instrumentOf(t, envelope))
		}
	}
	want := []string{"AAAA", "ZZZZ"}
	if len(order) != len(want) {
		t.Fatalf("got %d end-of-stream expiries %v, want %v", len(order), order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("expiries arrived in order %v, want %v", order, want)
		}
	}
}

// TestAnInputAfterTheStreamEndedFailsClosed: the end-of-stream event states
// that there is no more input. A later one contradicts it, and a contradiction
// is a defect in the producer, not something to absorb.
func TestAnInputAfterTheStreamEndedFailsClosed(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()

	t.Run("a bar", func(t *testing.T) {
		t.Parallel()
		newStream(t, cfg).
			bars(breakoutBars("AAPL")).
			endOfStream(day(56)).
			bar(quietBar("AAPL")).
			wantRunError("input stream has already ended")
	})

	t.Run("a second end-of-stream event", func(t *testing.T) {
		t.Parallel()
		newStream(t, cfg).
			bars(breakoutBars("AAPL")).
			endOfStream(day(56)).
			endOfStream(day(57)).
			wantRunError("input stream has already ended")
	})
}

// TestAnEndOfStreamEventBeforeAConfigurationFailsClosed: every other input
// requires a configuration first, and this one is no different — a stream
// consisting of nothing but an end-of-stream event would otherwise mark a
// run complete that never ran.
func TestAnEndOfStreamEventBeforeAConfigurationFailsClosed(t *testing.T) {
	t.Parallel()

	reducer, err := strategy.NewReducer(testStrategyVersion, validConfigurationPayload())
	if err != nil {
		t.Fatalf("NewReducer() error = %v", err)
	}
	engine, err := replay.New(reducer)
	if err != nil {
		t.Fatalf("replay.New() error = %v", err)
	}

	_, err = engine.Run(context.Background(), []event.Envelope{runCompletedEnvelope(t, 1, day(56))})
	if err == nil {
		t.Fatal("Run() error = nil, want a refusal")
	}
	if !strings.Contains(err.Error(), "before a configuration event") {
		t.Fatalf("Run() error = %v, want the same wording every other input uses", err)
	}
}

// TestTheStreamCannotEndBeforeTheLastBarItDelivered: the end-of-stream
// instant is what every expiry is stamped with, so a producer that states
// one earlier than the data it already sent fails closed rather than
// recording an expiry that predates its own bar.
func TestTheStreamCannotEndBeforeTheLastBarItDelivered(t *testing.T) {
	t.Parallel()

	newStream(t, validConfigurationPayload()).
		bars(breakoutBars("AAPL")).
		endOfStream(day(55)).
		wantRunError("precedes")
}

// endOfStreamAt appends an end-of-stream envelope after mutate has had a
// chance to change it, for the cases where what is wrong is the envelope
// rather than the run.
func (s *stream) endOfStreamMutated(at time.Time, mutate func(*event.Envelope)) *stream {
	s.seq++
	envelope := runCompletedEnvelope(s.t, s.seq, at)
	mutate(&envelope)
	envelope.PayloadHash = event.HashPayload(envelope.Payload)
	s.envelopes = append(s.envelopes, envelope)
	return s
}

// TestAnEndOfStreamEventAtTheWrongSchemaVersionFailsClosed holds the last
// input of a run to the same rule as the first: a schema this build was not
// written against is rejected, never silently upgraded, until an explicit
// upcaster exists (ADR 0015). The end-of-stream event is the one that
// expires everything still outstanding, so reading it under a schema whose
// meaning is unknown would terminate a run on a guess.
func TestAnEndOfStreamEventAtTheWrongSchemaVersionFailsClosed(t *testing.T) {
	t.Parallel()

	newStream(t, validConfigurationPayload()).
		endOfStreamMutated(day(56), func(e *event.Envelope) {
			e.SchemaVersion = event.RunCompletedSchemaVersion + 1
		}).
		wantRunError("run completed payload schema version", "ADR 0015")
}

func TestAnUndecodableEndOfStreamPayloadFailsClosed(t *testing.T) {
	t.Parallel()

	newStream(t, validConfigurationPayload()).
		endOfStreamMutated(day(56), func(e *event.Envelope) {
			e.Payload = []byte(`[]`)
		}).
		wantRunError("decode run completed payload")
}
