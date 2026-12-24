package shadow

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// countingCandidate is echo at version, counting the inputs it is given.
func countingCandidate(version string, applied *int, build func(event.Envelope) []event.Envelope) replay.Handler {
	return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		*applied++
		return echo{version: version, build: build}.Apply(ctx, in)
	})
}

// recordedVersions are versions a recorded record may carry instead of its
// header's (testVersion), each refused but the build alone (ADR 0016).
var recordedVersions = []struct {
	name, version string
	refused       bool
}{
	{"another strategy", "momentum/1.0.0+recorded", true},
	{"other rules", "boost/1.2.0+recorded", true},
	{"rules that sort equally", "boost/1.0+recorded", true},
	{"unreadable", "garbage", true},
	{"no build", "boost/1.0.0", true},
	{"another build", "boost/1.0.0+another-build", false},
}

// replayWithRecorded replays recovery with its record at position (from 1)
// carrying version, and checks the replay refuses it, naming that record,
// before the candidate is given any input, or replays it as before when only
// the build differs.
func replayWithRecorded(t *testing.T, recovery journal.Recovery, position int, build func(event.Envelope) []event.Envelope) {
	t.Helper()
	for _, tc := range recordedVersions {
		t.Run(tc.name, func(t *testing.T) {
			changed := recovery
			changed.Entries = append([]journal.Entry(nil), recovery.Entries...)
			changed.Entries[position-1].Envelope.StrategyVersion = tc.version
			applied := 0
			run, err := Replay(t.Context(), changed, countingCandidate(testVersion, &applied, build), testVersion)
			if !tc.refused {
				if err != nil || len(run.Differences) != 0 {
					t.Fatalf("a build difference alone changed the replay: %+v, err = %v", run, err)
				}
				return
			}
			if !errors.Is(err, ErrRecordedIdentity) || !strings.Contains(err.Error(), "record "+strconv.Itoa(position)+" ") {
				t.Fatalf("want record %d refused, got %+v, err = %v", position, run, err)
			}
			if applied != 0 || run.Inputs != 0 || len(run.Sessions) != 0 {
				t.Fatalf("the replay applied %d input(s) before refusing: %+v", applied, run)
			}
		})
	}
}

// TestARecordedDecisionMustCarryItsHeadersIdentity: a recorded decision,
// in the first group or a later one, naming another strategy or rules than
// its log's header refuses the whole log before any input is applied, so the
// candidate's matching decision cannot pass by taking the recorded version
// (ADR 0016; docs/manual/shadow-replay.md, "What can go wrong").
func TestARecordedDecisionMustCarryItsHeadersIdentity(t *testing.T) {
	recovery := recorded(t, echo{version: testVersion}, sessionInputs(t))
	for _, position := range []int{2, 6} {
		t.Run("record "+strconv.Itoa(position), func(t *testing.T) {
			replayWithRecorded(t, recovery, position, nil)
		})
	}
}

// TestTheOpeningInputMustCarryItsHeadersIdentity: so must the input a log
// opens with, its configuration in an engine's log.
func TestTheOpeningInputMustCarryItsHeadersIdentity(t *testing.T) {
	replayWithRecorded(t, recorded(t, echo{version: testVersion}, sessionInputs(t)), 1, nil)
}

// TestARecordedRefusalMarkMustCarryItsHeadersIdentity: a refusal mark is a
// decision, at either version, and is refused like one before it is read as
// evidence.
func TestARecordedRefusalMarkMustCarryItsHeadersIdentity(t *testing.T) {
	for _, version := range []uint32{event.InputRefusedSchemaVersion, event.InputProcessingFailedVersion} {
		t.Run("version "+strconv.Itoa(int(version)), func(t *testing.T) {
			mark := func(in event.Envelope) []event.Envelope {
				m := refusalMark(t, in, "stale")
				m.SchemaVersion = version
				return []event.Envelope{m}
			}
			recovery := recorded(t, echo{version: testVersion, build: mark}, []event.Envelope{markInput(t)})
			replayWithRecorded(t, recovery, 2, mark)
		})
	}
}

// laterInputs are a session close, then the engine's run approval and a
// Flex input, then a plain input after them, each recorded at testVersion.
func laterInputs(t *testing.T) []event.Envelope {
	t.Helper()
	sessions := sessionInputs(t)
	at := sessions[0].EventTime
	approval := envelope(t, "operator-run-approved:test", event.OperatorRunApprovedEventType, at, 2, map[string]any{"approved": true})
	approval.SchemaVersion, approval.Source = event.OperatorRunApprovedSchemaVersion, "engine"
	flex := envelope(t, "flex-status:test", event.FlexStatusEventType, at, 3, map[string]any{"checked_at": at})
	flex.SchemaVersion, flex.Source = event.FlexStatusSchemaVersion, event.FlexSource
	sessions[1].Sequence = 4
	return []event.Envelope{sessions[0], approval, flex, sessions[1]}
}

// TestALaterInputMustCarryItsHeadersIdentity: every input after the opening
// one, the engine's run approval and Flex inputs included, is stamped with
// the run's strategy version, so one naming another strategy or rules than
// its log's header refuses the whole log before any input is applied, named
// by its position (ADR 0016; docs/manual/shadow-replay.md, "What can go
// wrong").
func TestALaterInputMustCarryItsHeadersIdentity(t *testing.T) {
	recovery := recorded(t, echo{version: testVersion}, laterInputs(t))
	for _, tc := range []struct {
		name     string
		position int
	}{{"run approval", 3}, {"Flex input", 5}, {"plain input", 7}} {
		t.Run(tc.name, func(t *testing.T) {
			if got := recovery.Entries[tc.position-1]; got.Kind != journal.KindInput {
				t.Fatalf("record %d is %s %s, not an input", tc.position, got.Kind, got.Envelope.Type)
			}
			replayWithRecorded(t, recovery, tc.position, nil)
		})
	}
}

// TestAHeaderWhoseRulesAreNotNumbersIsRefused: a header's rules must be
// dot-separated numbers even when every record repeats them, and an
// unreadable header is refused before any record is compared with it.
func TestAHeaderWhoseRulesAreNotNumbersIsRefused(t *testing.T) {
	for _, version := range []string{"boost/1.x+recorded", "boost/01.0+recorded", "garbage", ""} {
		t.Run(version, func(t *testing.T) {
			recovery := recorded(t, echo{version: version}, sessionInputs(t))
			recovery.Header.StrategyVersion = version
			for i := range recovery.Entries {
				recovery.Entries[i].Envelope.StrategyVersion = version
			}
			applied := 0
			run, err := Replay(t.Context(), recovery, countingCandidate(composedVersion, &applied, nil), composedVersion)
			if !errors.Is(err, ErrRecordedIdentity) || !strings.Contains(err.Error(), "header") || applied != 0 {
				t.Fatalf("want the header refused, got %+v, err = %v", run, err)
			}
		})
	}
}

// TestAValidHeaderCommittingNothingIsNoRun: a header that passes the
// identity check is still no run when the log commits no record.
func TestAValidHeaderCommittingNothingIsNoRun(t *testing.T) {
	recovery := journal.Recovery{Header: journal.NewLogHeader("sha256:test", testVersion)}
	if _, err := Replay(t.Context(), recovery, echo{version: testVersion}, testVersion); err == nil || errors.Is(err, ErrRecordedIdentity) ||
		!strings.Contains(err.Error(), "commits no record") {
		t.Fatalf("want a log committing nothing refused as no run, got %v", err)
	}
}
