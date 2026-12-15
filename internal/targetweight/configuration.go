package targetweight

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// DecodeConfiguration decodes a target-weight configuration strictly: a
// field this build does not know is refused, never ignored. It applies no
// default and validates nothing, so a configuration read back from a
// durable log stays as recorded (ADR 0026, amendment of 2026-10-31).
func DecodeConfiguration(raw []byte) (event.TargetWeightConfigurationPayload, error) {
	var cfg event.TargetWeightConfigurationPayload
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return event.TargetWeightConfigurationPayload{}, err
	}
	return cfg, nil
}

// LoadConfiguration reads the configuration file at path, its bytes given,
// as the engine runs it: decoded strictly, with nothing after the one JSON
// value, the load-time defaults applied (ADR 0026, amendment of 2026-10-31),
// then validated.
func LoadConfiguration(path string, raw []byte) (event.TargetWeightConfigurationPayload, error) {
	cfg, err := DecodeConfiguration(raw)
	if err == nil {
		// A decoder stops after the first value; Unmarshal refuses more.
		var whole json.RawMessage
		err = json.Unmarshal(raw, &whole)
	}
	if err != nil {
		return event.TargetWeightConfigurationPayload{}, fmt.Errorf("decode the target-weight configuration in %s: %w", path, err)
	}
	cfg.DefaultCashBuffer()
	if err := cfg.Validate(); err != nil {
		return event.TargetWeightConfigurationPayload{}, fmt.Errorf("the configuration in %s is invalid: %w", path, err)
	}
	return cfg, nil
}

// NewGate builds the hard-limit gate a validated configuration's account
// runs under (ADR 0026, point 3): Boost's margin account gate, or the IRA's
// at its quantity scale and rounding slack. The handler and any check of
// the limits outside it build the gate here, so they cannot differ.
func NewGate(cfg event.TargetWeightConfigurationPayload) (*risklimit.Gate, error) {
	maxSnapshotAge := time.Duration(cfg.Execution.MaxSnapshotAge) * time.Minute
	switch cfg.StrategyID {
	case event.TargetWeightStrategyBoost:
		gate, err := risklimit.NewGate(cfg.AccountID, cfg.Limits, cfg.Mode, maxSnapshotAge)
		if err != nil {
			return nil, fmt.Errorf("targetweight: %w", err)
		}
		return gate, nil
	case event.TargetWeightStrategyMomentum:
		gate, err := risklimit.NewIRAGate(cfg.AccountID, cfg.Limits, cfg.Mode, cfg.Execution.MaxFeesPerOrder, maxSnapshotAge)
		if err != nil {
			return nil, fmt.Errorf("targetweight: %w", err)
		}
		if err := gate.SetQuantityScale(cfg.Execution.QuantityScale()); err != nil {
			return nil, err
		}
		if cfg.Execution.ShareQuantity == event.ShareQuantityFractional {
			if err := gate.SetRoundingSlackPerOrder(cfg.Execution.RoundingSlack()); err != nil {
				return nil, err
			}
		}
		return gate, nil
	}
	return nil, fmt.Errorf("targetweight: strategy %q has no limits gate", cfg.StrategyID)
}
