package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// composition is the strategy this run decides under, selected by its
// configuration: the handler every input is applied to, the run's identity
// (ADR 0016), and the configuration input that opens its journal.
type composition struct {
	handler replay.Handler
	// The composition chooses the recorder before any input, including
	// on resume. Only tests enable account-state checks (ADR 0030 §§1, 3).
	recorder          recorderKind
	configurationHash string
	strategyVersion   string
	configEnvelope    event.Envelope
	// mode is the trading mode the configuration declares (ADR 0026, point
	// 6, "Identity").
	mode string
	// accountID is the account the configuration names.
	accountID string
	// strategyID is the strategy the configuration names (boost or
	// momentum), whose state in force an approval must state.
	strategyID string
	// adapter is the adapter the configuration names (ADR 0025, point 3),
	// the one a serving engine accepts.
	adapter string
}

type recorderKind uint8

const (
	plainDurableRecorder recorderKind = iota + 1
	accountStateRecorder
)

// constructor resolves the choice before log creation. Both choices bind
// the handler to the run's durable log before any input (ADR 0027 §4).
func (kind recorderKind) constructor(handler replay.Handler) (func(*journal.LogWriter) *journal.Recorder, error) {
	if journal.IsNilHandler(handler) {
		return nil, errors.New("engine: the recorder requires a handler")
	}
	writer, writesState := handler.(journal.AccountStateWriter)
	switch kind {
	case plainDurableRecorder:
		if writesState {
			return nil, journal.ErrAccountStateRecorderRequired
		}
		return func(log *journal.LogWriter) *journal.Recorder {
			return journal.NewDurableRecorder(handler, log, durableRecordLimit)
		}, nil
	case accountStateRecorder:
		if !writesState {
			return nil, errors.New("engine: the account-state recorder requires an account-state writer")
		}
		return func(log *journal.LogWriter) *journal.Recorder {
			return journal.NewAccountStateRecorder(writer, log, durableRecordLimit)
		}, nil
	default:
		return nil, errors.New("engine: the composition chose no recorder")
	}
}

// configurationKind is the one field read before a configuration is decoded:
// the id of the strategy it names, looked up in liveStrategies.
type configurationKind struct {
	StrategyID string `json:"strategy_id"`
}

// liveStrategy is one entry of the registry the engine selects from: the
// strategy_id a configuration names, and how that strategy is composed from
// the configuration's bytes (ADR 0029, point 2).
type liveStrategy struct {
	id string
	// compose composes the strategy from a configuration file's bytes, its
	// load-time defaults applied.
	compose func(path string, raw []byte, build string, asOf time.Time) (composition, error)
	// configurationType is the event type of the configuration input that
	// opens the strategy's journal and durable log.
	configurationType string
	// composeRecorded composes the strategy from the configuration payload a
	// durable log recorded, with no load-time default applied, so the shadow
	// replay re-decides exactly what was recorded (ADR 0026, amendment of
	// 2026-10-31: replay never applies the new-load default;
	// docs/manual/shadow-replay.md).
	composeRecorded func(path string, payload []byte, build string, asOf time.Time) (composition, error)
}

// liveStrategies is the one registry of the strategies the engine runs
// (ADR 0029, point 2). Each is its own module behind the strategy interface
// (AGENTS.md rule 4): Boost and Momentum are the target-weight strategies of
// ADR 0026, both composed by composeTargetWeight. An id not listed here is
// refused at start; there is no fallback strategy. docs/development.md,
// "Adding a strategy", says what a new entry needs.
var liveStrategies = []liveStrategy{
	{id: event.TargetWeightStrategyBoost, compose: composeTargetWeight,
		configurationType: event.TargetWeightConfigurationEventType, composeRecorded: composeRecordedTargetWeight},
	{id: event.TargetWeightStrategyMomentum, compose: composeTargetWeight,
		configurationType: event.TargetWeightConfigurationEventType, composeRecorded: composeRecordedTargetWeight},
}

// liveStrategyIDs lists the registry's ids in registry order.
func liveStrategyIDs() []string {
	ids := make([]string, 0, len(liveStrategies))
	for _, s := range liveStrategies {
		ids = append(ids, s.id)
	}
	return ids
}

// errNotLiveStrategy marks a configuration whose strategy_id the registry
// does not hold.
var errNotLiveStrategy = errors.New("not a live strategy")

// compose reads the configuration at path and composes the live strategy
// its strategy_id names (ADR 0029, point 2). Boost ("boost", the joint
// account) and Momentum ("momentum", an IRA) get the target-weight handler,
// which decides that strategy, plans each decision's orders and passes them
// through the risk gate (internal/targetweight, internal/orderplan,
// internal/risklimit; ADR 0026, points 1 to 3 and 6). Its first session
// decided is asOf: sessions before it only feed the indicators, and asOf is
// the configuration input's own time, so a replay reads it back from the
// journal. Any other id is refused, wrapping errNotLiveStrategy.
func compose(path, build string, asOf time.Time) (composition, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return composition{}, fmt.Errorf("engine: read the configuration: %w", err)
	}
	var kind configurationKind
	if err := json.Unmarshal(raw, &kind); err != nil {
		return composition{}, fmt.Errorf("engine: decode the configuration in %s: %w", path, err)
	}
	for _, s := range liveStrategies {
		if s.id == kind.StrategyID {
			return s.compose(path, raw, build, asOf)
		}
	}
	return composition{}, fmt.Errorf("engine: the configuration in %s: strategy_id %q is %w: the engine runs only %s (ADR 0029, point 2)",
		path, kind.StrategyID, errNotLiveStrategy, strings.Join(liveStrategyIDs(), " or "))
}

func composeTargetWeight(path string, raw []byte, build string, asOf time.Time) (composition, error) {
	cfg, err := targetweight.LoadConfiguration(path, raw)
	if err != nil {
		return composition{}, fmt.Errorf("engine: %w", err)
	}
	// D7-L is retired: refuse it only at file load. Replay must still
	// compose recorded D7-L runs (ADR 0026, "Note (2026-12-23): D7-L is
	// retired"; docs/manual/momentum-minimum-lot.md).
	if cfg.Execution.ShareQuantity == event.ShareQuantityMinimumLot {
		return composition{}, fmt.Errorf("engine: the configuration in %s: D7-L (execution.share_quantity %q) is retired. Only D7-F (%q) is accepted",
			path, cfg.Execution.ShareQuantity, event.ShareQuantityFractional)
	}
	return composeTargetWeightConfiguration(path, cfg, build, asOf)
}

// composeRecordedTargetWeight composes a target-weight configuration read
// back from a durable log, as recorded: no load-time default is applied
// (ADR 0026, amendment of 2026-10-31).
func composeRecordedTargetWeight(path string, payload []byte, build string, asOf time.Time) (composition, error) {
	cfg, err := decodeTargetWeight(path, payload)
	if err != nil {
		return composition{}, err
	}
	return composeTargetWeightConfiguration(path, cfg, build, asOf)
}

// decodeTargetWeight decodes a target-weight configuration strictly: a
// field this build does not know, or anything after the configuration, is
// refused, never ignored.
func decodeTargetWeight(path string, raw []byte) (event.TargetWeightConfigurationPayload, error) {
	cfg, err := targetweight.DecodeConfiguration(raw)
	if err != nil {
		return event.TargetWeightConfigurationPayload{}, fmt.Errorf("engine: decode the target-weight configuration in %s: %w", path, err)
	}
	return cfg, nil
}

// composeTargetWeightConfiguration composes the target-weight handler for a
// decoded configuration: validated, then the handler, its run identity and
// its configuration input. A configuration loaded from a file has had the
// load-time defaults applied (composeTargetWeight); one read back from a
// durable log keeps what it recorded (composeRecordedTargetWeight, the
// shadow replay).
func composeTargetWeightConfiguration(path string, cfg event.TargetWeightConfigurationPayload, build string, asOf time.Time) (composition, error) {
	if err := cfg.Validate(); err != nil {
		return composition{}, fmt.Errorf("engine: the configuration in %s is invalid: %w", path, err)
	}
	rules := targetweight.BoostRulesVersion
	if cfg.StrategyID == event.TargetWeightStrategyMomentum {
		rules = targetweight.MomentumRulesVersion
	}
	strategyVersion := event.ComposeStrategyVersion(cfg.StrategyID, rules, build)
	handler, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: asOf})
	if err != nil {
		return composition{}, fmt.Errorf("engine: %w", err)
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return composition{}, fmt.Errorf("engine: encode the configuration payload: %w", err)
	}
	hash := handler.ConfigurationHash()
	envelope := event.Envelope{
		ID:                "configuration:" + hash,
		Type:              event.TargetWeightConfigurationEventType,
		SchemaVersion:     cfg.SchemaVersion(),
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		EventTime:         asOf,
		RecordedAt:        asOf,
		Sequence:          configurationSequence,
		Source:            sourceEngine,
		StrategyVersion:   strategyVersion,
		ConfigurationHash: hash,
		PayloadHash:       event.HashPayload(encoded),
		Payload:           encoded,
	}
	return composition{
		handler: handler, recorder: plainDurableRecorder,
		configurationHash: hash, strategyVersion: strategyVersion,
		configEnvelope: envelope, mode: cfg.Mode, accountID: cfg.AccountID, strategyID: cfg.StrategyID, adapter: cfg.Adapter,
	}, nil
}

// checkSendingGate refuses -mode live: a live engine releases its orders
// marked to be sent to a live account, and no live order goes out before the
// limited-live gate (AGENTS.md rule 5; docs/live-trading/plan.md section 9,
// Phase 5). Paper sends only to a paper account, which the configuration
// binds to its mode (event.PaperAccountPrefix), so -mode paper is the one
// mode that releases orders to send. Checked before anything is created.
func checkSendingGate(declared string) error {
	if declared == modeLive {
		return errors.New("engine: -mode live is refused until the limited-live gate (AGENTS.md rule 5; docs/live-trading/plan.md section 9, Phase 5): only -mode paper, bound to a paper account, releases orders to send")
	}
	return nil
}

// checkModeBinding refuses a run whose declared -mode is not the mode its
// configuration was hashed with: the mode is part of the configuration's
// identity (ADR 0026, point 6), so a dry-run configuration can never be
// started as paper or live, nor the reverse.
func checkModeBinding(declared string, c composition) error {
	if declared == c.mode {
		return nil
	}
	return fmt.Errorf("engine: -mode %s does not match the configuration's mode %q; the mode is part of the hashed configuration (ADR 0026, point 6), so start the engine with the mode the configuration declares", declared, c.mode)
}
