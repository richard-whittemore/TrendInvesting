package event_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A fresh run starts from an approval of version 2 or later: version 1
// could not state an incident's cash scope (ADR 0015; ADR 0019, amended
// 2026-09-24).
func TestOperatorRunApprovedVersionsStartAtTheCashScope(t *testing.T) {
	want := []uint32{2, 3, 4, 5, 6, 7, 8}
	if got := event.OperatorRunApprovedVersions(); !slices.Equal(got, want) {
		t.Fatalf("OperatorRunApprovedVersions() = %v, want %v", got, want)
	}
	if event.OperatorRunApprovedCashScopeVersion != 2 || event.OperatorRunApprovedNoCashScopeVersion != 1 {
		t.Fatalf("cash scope versions = %d and %d, want 2 and 1", event.OperatorRunApprovedCashScopeVersion, event.OperatorRunApprovedNoCashScopeVersion)
	}
}

// A reader of an old journal reads version 1 as well, as it was written.
func TestOperatorRunApprovedRecordedVersionsReadVersionOne(t *testing.T) {
	want := []uint32{1, 2, 3, 4, 5, 6, 7, 8}
	if got := event.OperatorRunApprovedRecordedVersions(); !slices.Equal(got, want) {
		t.Fatalf("OperatorRunApprovedRecordedVersions() = %v, want %v", got, want)
	}
}

// The order decisions' version 1 has a name, as every other version does.
func TestOrderDecisionVersionOneIsNamed(t *testing.T) {
	if event.OrderReleasedInstrumentVersion != 1 || event.OrderRefusedInstrumentVersion != 1 {
		t.Fatalf("version 1 constants = %d and %d, want 1", event.OrderReleasedInstrumentVersion, event.OrderRefusedInstrumentVersion)
	}
	if got := event.OrderReleasedVersions(); got[0] != event.OrderReleasedInstrumentVersion {
		t.Fatalf("OrderReleasedVersions() = %v, want it to start at version 1", got)
	}
}

// The refusal of an unknown decision version names every version a
// decision may have, the fractional one included.
func TestTargetsDecidedRefusalNamesTheFractionalVersion(t *testing.T) {
	err := validTargetsDecided().ValidateSchema(event.TargetsDecidedFractionalVersion + 1)
	if err == nil {
		t.Fatal("version 12 accepted")
	}
	if !strings.Contains(err.Error(), "versions 1 to 10") || !strings.Contains(err.Error(), "version 11") {
		t.Fatalf("refusal %q does not name whole-share versions 1 to 10 and fractional version 11", err)
	}
}

// The engine's states have one set of names; Normal is the state with
// neither Degraded nor Halted in force.
func TestEngineStateNormal(t *testing.T) {
	if event.EngineStateNormal != "normal" {
		t.Fatalf("EngineStateNormal = %q, want normal", event.EngineStateNormal)
	}
}

// A skip's fractional version is named as every other type's fractional
// version is, <Type>FractionalVersion (ADR 0026, D7-F), and a reader accepts
// it alongside the whole-share version (ADR 0015).
func TestOrderSkippedFractionalVersionIsNamedLikeItsSiblings(t *testing.T) {
	if event.OrderSkippedFractionalVersion != 2 {
		t.Fatalf("OrderSkippedFractionalVersion = %d, want 2", event.OrderSkippedFractionalVersion)
	}
	want := []uint32{event.OrderSkippedSchemaVersion, event.OrderSkippedFractionalVersion}
	if got := event.OrderSkippedVersions(); !slices.Equal(got, want) {
		t.Fatalf("OrderSkippedVersions() = %v, want %v", got, want)
	}
}
