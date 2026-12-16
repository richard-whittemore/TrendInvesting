package event_test

import (
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestRecomputeNAtAddIsPartOfTheConfigurationIdentity pins ADR 0006's Variant
// that recomputes N at each Add to its own configuration hash, so its results
// can never pass for the Baseline's.
func TestRecomputeNAtAddIsPartOfTheConfigurationIdentity(t *testing.T) {
	cfg := validConfiguration()
	baseline := event.ConfigurationHash(cfg)
	cfg.RecomputeNAtAdd = true
	if baseline == event.ConfigurationHash(cfg) {
		t.Fatal("Variant missing from configuration identity")
	}
}
