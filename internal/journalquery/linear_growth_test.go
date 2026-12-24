package journalquery_test

import (
	"testing"
	"time"
)

// sleepingLoad stands in for a load whose cost is cost(len(raw)), with the
// first burst calls on the larger input slowed by spike, as a loaded runner
// slows a few timings in a row.
func sleepingLoad(cost func(keys int) time.Duration, large, burst int, spike time.Duration) func(raw []byte) {
	slowed := 0
	return func(raw []byte) {
		d := cost(len(raw))
		if len(raw) == large && slowed < burst {
			slowed++
			d += spike
		}
		time.Sleep(d)
	}
}

func keysOf(n int) []byte { return make([]byte, n) }

// TestGrowthOfRidesOutALoadBurst: a linear load that a burst of runner load
// slows for several timings in a row still counts as linear, so the
// linear-time checks guard the repeated-key read (docs/manual/journal-query.md,
// "Refused reports") without failing on a busy machine.
func TestGrowthOfRidesOutALoadBurst(t *testing.T) {
	const n = 100
	linear := func(keys int) time.Duration { return time.Duration(keys) * 10 * time.Microsecond }
	growth := growthOf(t, n, keysOf, sleepingLoad(linear, 8*n, 3, 50*time.Millisecond))
	if growth > linearGrowthLimit {
		t.Errorf("a linear load slowed by a burst grew %.1f times, want under %d", growth, linearGrowthLimit)
	}
}

// TestGrowthOfStillRefusesAQuadraticLoad: however the timings are repeated, a
// load whose cost grows with the square of the keys is never reported as
// linear (docs/manual/journal-query.md, "Refused reports").
func TestGrowthOfStillRefusesAQuadraticLoad(t *testing.T) {
	const n = 100
	quadratic := func(keys int) time.Duration { return time.Duration(keys*keys) * 100 * time.Nanosecond }
	growth := growthOf(t, n, keysOf, sleepingLoad(quadratic, 8*n, 0, 0))
	if growth <= linearGrowthLimit {
		t.Errorf("a quadratic load grew %.1f times, want over %d", growth, linearGrowthLimit)
	}
}
