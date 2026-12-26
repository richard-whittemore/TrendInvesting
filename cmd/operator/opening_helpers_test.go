package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// validOpening is a valid synthetic configuration of strategy (boost or
// momentum, the latter fractional, D7-F) naming account, loaded as the
// engine loads its configuration (targetweight.LoadConfiguration). Its mode
// is live: these tests' logs are of runs that send orders, so their reports
// and sales are read as a sending run's, never refused as a dry-run's (ADR
// 0026, point 3, "Mode"); paper would name a DU account, and live accepts
// the synthetic accounts these tests name. A live momentum configuration
// names its account type (ADR 0026, amendment of 2026-12-25, "Live
// refusals"); the fixture's settled-cash rule pairs only with margin, and a
// live cash-account configuration is refused.
func validOpening(t *testing.T, strategy, account string) event.TargetWeightConfigurationPayload {
	t.Helper()
	path := "../engine/testdata/boost-dry-run.json"
	if strategy == event.TargetWeightStrategyMomentum {
		path = "../engine/testdata/momentum-d7f-dry-run.json"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := targetweight.LoadConfiguration(path, raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AccountID, cfg.Mode = account, event.TradingModeLive
	if strategy == event.TargetWeightStrategyMomentum {
		cfg.Execution.AccountType = event.AccountTypeMargin
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// opening is a log's opening configuration as recorded: its payload (a
// configuration, or json.RawMessage for bytes as written), the schema
// version its envelope states and the configuration hash the header and
// every record stamp.
type opening struct {
	payload any
	schema  uint32
	hash    string
}

// derived is cfg's opening as the engine records it: at cfg's own schema
// version, under its configuration hash (ADR 0016's derivation).
func derived(cfg event.TargetWeightConfigurationPayload) opening {
	return opening{payload: cfg, schema: cfg.SchemaVersion(), hash: event.TargetWeightConfigurationHash(cfg)}
}

// underHash is cfg recorded at its own schema version under hash, which the
// header and every record stamp.
func underHash(cfg event.TargetWeightConfigurationPayload, hash string) opening {
	return opening{payload: cfg, schema: cfg.SchemaVersion(), hash: hash}
}

// withMode is cfg in mode.
func withMode(cfg event.TargetWeightConfigurationPayload, mode string) event.TargetWeightConfigurationPayload {
	cfg.Mode = mode
	return cfg
}

// atSchema is o recorded at schema instead.
func atSchema(o opening, schema uint32) opening {
	o.schema = schema
	return o
}

// withExtra is o's payload with an unknown top-level field added, as written.
func withExtra(t *testing.T, o opening) opening {
	t.Helper()
	raw, err := json.Marshal(o.payload)
	if err != nil {
		t.Fatal(err)
	}
	o.payload = json.RawMessage(append(raw[:len(raw)-1], []byte(`,"extra":1}`)...))
	return o
}
