package targetweight

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A decision uses a mark recorded at or after its session's close
// (docs/manual/states-and-kill-switch.md, "Orders the gate refuses") and not
// superseded by a later unavailable observation. A pick without one is
// withheld (ADR 0026, amendment of 2026-10-29). A mark and a failure at the
// same instant can't arise in a run; those cases pin that a tie is unusable.
func TestUsableMarkBoundaries(t *testing.T) {
	session := time.Date(2025, 1, 31, 21, 0, 0, 0, time.UTC)
	after := func(d time.Duration) *time.Time {
		at := session.Add(d)
		return &at
	}
	elsewhere := session.In(time.FixedZone("UTC-5", -5*60*60))
	for _, tc := range []struct {
		name          string
		mark, failure *time.Time // nil is never recorded
		want          bool
	}{
		{"nothing recorded", nil, nil, false},
		{"failure only", nil, after(time.Minute), false},
		{"mark just before the session", after(-time.Nanosecond), nil, false},
		{"mark at the session", after(0), nil, true},
		{"mark at the session's instant in another zone", &elsewhere, nil, true},
		{"mark after the session", after(time.Minute), nil, true},
		{"mark before the session, after a failure", after(-time.Minute), after(-time.Hour), false},
		{"mark at the session, failure before it", after(0), after(-time.Nanosecond), true},
		{"mark and failure both at the session", after(0), after(0), false},
		{"mark and failure at the same later instant", after(time.Minute), after(time.Minute), false},
		{"mark just after the failure", after(time.Minute + time.Nanosecond), after(time.Minute), true},
		{"failure just after the mark", after(time.Minute), after(time.Minute + time.Nanosecond), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Another instrument's usable mark and late failure never count.
			r := &momentumRun{
				marks:       map[string]event.MarkRecordedPayload{"BBB": {InstrumentID: "BBB", AsOf: *after(time.Minute), Price: 7}},
				unavailable: map[string]event.MarkUnavailablePayload{"CCC": {InstrumentID: "CCC", AsOf: *after(time.Hour)}},
			}
			var want event.MarkRecordedPayload
			if tc.mark != nil {
				r.marks["AAA"] = event.MarkRecordedPayload{InstrumentID: "AAA", AsOf: *tc.mark, Price: 100}
			}
			if tc.failure != nil {
				r.unavailable["AAA"] = event.MarkUnavailablePayload{InstrumentID: "AAA", AsOf: *tc.failure}
			}
			if tc.want {
				want = r.marks["AAA"]
			}
			if got, usable := r.usableMark("AAA", session); usable != tc.want || got != want {
				t.Errorf("usableMark = %+v, %t; want %+v, %t", got, usable, want, tc.want)
			}
			if withheld := r.missingMark("AAA", session) != nil; withheld == tc.want {
				t.Errorf("missingMark withheld = %t, want %t", withheld, !tc.want)
			}
		})
	}
}
