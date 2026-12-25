package restart

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// PreviousRun returns the strategy a previous run's log was recorded under,
// refusing, for a person to act on, a log that is not accountID's or whose
// identity cannot be read without doubt (fail closed, AGENTS.md;
// docs/manual/restart.md, "A previous run of another account"). Nothing a
// refused log records is inherited: not its latch, incident, sale attempt,
// pending cash or starting book.
//
// It holds only when the log's first entry is the engine's target-weight
// configuration input at sequence 1 (ADR 0027, amended 2026-10-17), with no
// ambiguous envelope; its payload repeats no top-level key, in any case
// (event.RefuseDuplicateKeys: a repeated key is ambiguous evidence, and the
// identity is never read from whichever copy a decoder keeps) and states
// "strategy_id" and "account_id" under exactly those names, each a
// non-empty string, the account accountID; and its stamp, the log's header
// and that entry agree on the run, naming the same strategy (ADR 0017's
// identity rule: the header is the log's identity, checked against its
// records; ADR 0016's composed strategy version). Before the account is
// compared, the configuration must be at a schema version this build hashes,
// decode strictly, hash by ADR 0016's derivation to the configuration hash
// its envelope records, and validate at its recorded schema version, so the
// stamps the header is checked against are the configuration's own and only
// a verified configuration is ever said to name another account. Comparisons
// are within this one log: different runs may differ in build and rules
// version, but a log at a schema this build cannot hash, or whose
// configuration this build does not accept, is refused.
func PreviousRun(recovery journal.Recovery, accountID, logName string) (string, error) {
	strategy, err := previousRun(recovery, accountID)
	if err != nil {
		return "", fmt.Errorf("restart: %s is refused as the previous run of account %q: %w; nothing it records is carried into a new run, so check which account and strategy wrote it and name the right log (docs/manual/restart.md)", logName, accountID, err)
	}
	return strategy, nil
}

func previousRun(recovery journal.Recovery, accountID string) (string, error) {
	if len(recovery.Entries) == 0 {
		return "", errors.New("it holds no opening configuration")
	}
	opening := recovery.Entries[0]
	env := opening.Envelope
	if !engineInput(opening) || env.Type != event.TargetWeightConfigurationEventType || env.Sequence != 1 {
		return "", fmt.Errorf("its first record %s is not the opening configuration the engine records at input sequence 1", env.ID)
	}
	if env.Ambiguity != "" {
		return "", fmt.Errorf("its opening configuration %s is ambiguous: %s", env.ID, env.Ambiguity)
	}
	if err := event.RefuseDuplicateKeys(env.Payload, "its opening configuration "+env.ID); err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(env.Payload, &fields); err != nil {
		return "", fmt.Errorf("its opening configuration %s does not decode: %w", env.ID, err)
	}
	strategy, err := identityField(fields, "strategy_id", env.ID)
	if err != nil {
		return "", err
	}
	account, err := identityField(fields, "account_id", env.ID)
	if err != nil {
		return "", err
	}
	if !slices.Contains(event.TargetWeightConfigurationVersions(), env.SchemaVersion) {
		return "", fmt.Errorf("its opening configuration %s is recorded at schema version %d, for which this build derives no configuration hash", env.ID, env.SchemaVersion)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := event.DecodeStrict(env.Payload, &cfg); err != nil {
		return "", fmt.Errorf("its opening configuration %s does not decode strictly: %w", env.ID, err)
	}
	if got := event.TargetWeightConfigurationHash(cfg); got != env.ConfigurationHash {
		return "", fmt.Errorf("its opening configuration %s hashes to %s, not the configuration hash %s it records", env.ID, got, env.ConfigurationHash)
	}
	if err := stampNames(env.StrategyVersion, strategy, "its opening configuration's strategy version"); err != nil {
		return "", err
	}
	header := journal.Header{ConfigurationHash: recovery.Header.ConfigurationHash, StrategyVersion: recovery.Header.StrategyVersion}
	if header.ConfigurationHash == "" || header.StrategyVersion == "" {
		return "", errors.New("its header names no configuration or strategy version")
	}
	if err := journal.CheckIdentity(header, []journal.Record{{Kind: opening.Kind, Envelope: env, Sequence: 1}}); err != nil {
		return "", fmt.Errorf("its opening configuration does not match its header: %w", err)
	}
	if err := cfg.ValidateSchema(env.SchemaVersion); err != nil {
		return "", fmt.Errorf("its opening configuration %s is not a valid configuration at schema version %d: %w", env.ID, env.SchemaVersion, err)
	}
	if account != accountID {
		return "", fmt.Errorf("its opening configuration %s names account %q", env.ID, account)
	}
	// CheckIdentity passing makes the header's strategy version the
	// opening stamp, already checked to name strategy above.
	return strategy, nil
}

// identityField reads key, by its exact name, as a non-empty JSON string; a
// case-variant alias counts as missing. A blank or padded value, or one that
// does not decode losslessly, is refused too (identityAmbiguity): the
// identity is never read from a value encoding/json silently replaced.
func identityField(fields map[string]json.RawMessage, key, id string) (string, error) {
	raw, ok := fields[key]
	var value string
	if !ok || json.Unmarshal(raw, &value) != nil || value == "" {
		return "", fmt.Errorf("its opening configuration %s states no %q as a non-empty string", id, key)
	}
	if reason := identityAmbiguity(key, raw); reason != "" {
		return "", fmt.Errorf("its opening configuration %s: %s", id, reason)
	}
	return value, nil
}

// stampNames refuses a strategy version that does not decompose (ADR 0016)
// or that names a strategy other than the configuration's.
func stampNames(version, strategy, what string) error {
	got, _, _, err := event.DecomposeStrategyVersion(version)
	if err != nil {
		return fmt.Errorf("%s does not decompose: %w", what, err)
	}
	if got != strategy {
		return fmt.Errorf("%s %q names strategy %q, but the configuration names %q", what, version, got, strategy)
	}
	return nil
}
