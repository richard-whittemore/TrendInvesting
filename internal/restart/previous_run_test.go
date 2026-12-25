package restart_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// momentumVersion is a Momentum run's composed strategy version (ADR 0016).
var momentumVersion = strings.Replace(boostVersion, "boost/", "momentum/", 1)

// identityRun is a synthetic recovery of one run: its header and opening
// configuration as the engine records them, with payload as the
// configuration's payload, recorded at schema, hash as the configuration
// hash of the header and the opening, and version as every stamp.
func identityRun(payload []byte, schema uint32, hash, version string) journal.Recovery {
	config := configurationEntry()
	config.Envelope.Payload = payload
	config.Envelope.SchemaVersion = schema
	config.Envelope.StrategyVersion = version
	config.Envelope.ConfigurationHash = hash
	return journal.Recovery{
		Header:  journal.NewLogHeader(hash, version),
		Entries: []journal.Entry{config},
	}
}

// Synthetic dry-run configurations, valid as recorded: Boost, and Momentum
// whole-share (D7-L, schema 7) and fractional (D7-F, schema 8), both with no
// cash buffer stated (ADR 0026, ADR 0015).
const (
	boostConfiguration = `{"strategy_id":"boost","account_id":"joint","mode":"dry-run","adapter":"ibkr",
		"boost":{"instrument_id":"SPY","invested_fraction":0.98,"boost_size":1.5,"rsi_period":2,"rsi_entry":10,"trend_days":200,"exit_sma":5,"warm_up_start":"2024-01-02"},
		"limits":{"max_exposure":1.5,"max_orders_per_decision":1,"max_order_fraction":1.5,"price_band":0.05,"excess_liquidity_warning":0.4,"excess_liquidity_urgent":0.2,"excess_liquidity_stale_minutes":30},
		"execution":{"max_snapshot_age_minutes":30}}`
	momentumBody = `"mode":"dry-run","adapter":"ibkr",
		"momentum":{"rule":"mom_trend","listing_type":"CS","universe_size":5,"min_price":5,"score_lookback":6,"score_skip":1,"volatility_returns":4,"top_n":2,"sector_cap":1,
			"inverse_volatility":true,"invested":0.98,"trend_instrument":"SPY","trend_closes":5,"risk_off_instrument":"IEF","risk_off_fraction":0.5,"rebalance_band":0.25,
			"universe_source":"massive","sector_sources":["ishares-iwv-gics","nasdaq-screener"],"universe_input":"bars","max_unlabelled_share":0.2},
		"glide":{"anchors":[{"age_years":38,"share":0},{"age_years":53,"share":0.308},{"age_years":65,"share":0.5},{"age_years":72,"share":0.7}],
			"retirement_age_years":65,"bond_funds":[{"instrument_id":"IEF","fraction":0.5},{"instrument_id":"SHY","fraction":0.5}],"birth":"1995-06"},
		"limits":{"max_exposure":1,"max_orders_per_decision":10,"max_order_fraction":0.9,"price_band":0.05},`
	momentumWholeShare = `{"strategy_id":"momentum","account_id":"joint",` + momentumBody + `
		"execution":{"cash_rule":"settled-cash","share_quantity":"minimum-lot","max_fees_per_order":1,"max_snapshot_age_minutes":30}}`
	momentumFractional = `{"strategy_id":"momentum","account_id":"joint",` + momentumBody + `
		"execution":{"cash_rule":"settled-cash","share_quantity":"fractional","fractional_increment":"1","max_fees_per_order":1,"max_snapshot_age_minutes":30}}`
)

// decodedConfiguration decodes raw strictly, as a durable log's configuration is
// read back (targetweight.DecodeConfiguration), then applies change.
func decodedConfiguration(t *testing.T, raw string, change func(*event.TargetWeightConfigurationPayload)) event.TargetWeightConfigurationPayload {
	t.Helper()
	cfg, err := targetweight.DecodeConfiguration([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(&cfg)
	}
	return cfg
}

// encodedConfiguration is cfg's payload as the engine records it.
func encodedConfiguration(t *testing.T, cfg event.TargetWeightConfigurationPayload) []byte {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// verifiedRun is the engine's own record of a run of cfg: at its schema
// version, under its derived configuration hash (ADR 0016), stamped version.
func verifiedRun(t *testing.T, cfg event.TargetWeightConfigurationPayload, version string) journal.Recovery {
	t.Helper()
	return identityRun(encodedConfiguration(t, cfg), cfg.SchemaVersion(), event.TargetWeightConfigurationHash(cfg), version)
}

// boostOf is the valid Boost configuration naming account.
func boostOf(t *testing.T, account string) event.TargetWeightConfigurationPayload {
	t.Helper()
	return decodedConfiguration(t, boostConfiguration, func(c *event.TargetWeightConfigurationPayload) { c.AccountID = account })
}

// TestPreviousRunAcceptsItsOwnAccountsRun: a log whose header, opening
// configuration and stamps agree, naming the configured account, is the
// account's previous run (ADR 0017's identity rule, ADR 0027).
func TestPreviousRunAcceptsItsOwnAccountsRun(t *testing.T) {
	strategy, err := restart.PreviousRun(verifiedRun(t, boostOf(t, "joint"), boostVersion), "joint", "run.log")
	if err != nil || strategy != event.TargetWeightStrategyBoost {
		t.Fatalf("PreviousRun = %q, %v; want boost, nil", strategy, err)
	}
}

// TestPreviousRunRefusesAnotherOrUnreadableIdentity: a log naming another
// account, or whose opening identity is missing, misplaced, ambiguous or
// contradicts its header or stamp, is refused for a person to act on, never
// inherited (fail closed, AGENTS.md; docs/manual/restart.md).
func TestPreviousRunRefusesAnotherOrUnreadableIdentity(t *testing.T) {
	own := func() journal.Recovery { return verifiedRun(t, boostOf(t, "joint"), boostVersion) }
	identityOnly := func(payload string) journal.Recovery {
		return identityRun([]byte(payload), event.TargetWeightConfigurationSchemaVersion, "sha256:cfg", boostVersion)
	}
	cases := []struct {
		name string
		run  func() journal.Recovery
		want string
	}{
		{"another account", func() journal.Recovery {
			return verifiedRun(t, boostOf(t, "other"), boostVersion)
		}, `names account "other"`},
		{"no account", func() journal.Recovery { return identityOnly(`{"strategy_id":"boost"}`) }, "account_id"},
		{"account not a string", func() journal.Recovery {
			return identityOnly(`{"strategy_id":"boost","account_id":7}`)
		}, "account_id"},
		{"account alias", func() journal.Recovery {
			return identityOnly(`{"strategy_id":"boost","Account_ID":"joint"}`)
		}, "account_id"},
		{"case-variant duplicate account", func() journal.Recovery {
			return identityOnly(`{"strategy_id":"boost","account_id":"joint","ACCOUNT_ID":"other"}`)
		}, "more than once"},
		{"duplicate account, other order", func() journal.Recovery {
			return identityOnly(`{"strategy_id":"boost","ACCOUNT_ID":"other","account_id":"joint"}`)
		}, "more than once"},
		{"payload not an object", func() journal.Recovery { return identityOnly(`["boost","joint"]`) }, "does not decode"},
		{"no strategy", func() journal.Recovery { return identityOnly(`{"account_id":"joint"}`) }, "strategy_id"},
		{"no entries", func() journal.Recovery {
			r := own()
			r.Entries = nil
			return r
		}, "opening"},
		{"configuration not from the engine", func() journal.Recovery {
			r := own()
			r.Entries[0].Envelope.Source = "test"
			return r
		}, "opening"},
		{"configuration not at sequence 1", func() journal.Recovery {
			r := own()
			r.Entries[0].Envelope.Sequence = 2
			return r
		}, "opening"},
		{"configuration not first", func() journal.Recovery {
			r := own()
			r.Entries = append([]journal.Entry{boostApproval(t, "approved", false, false)}, r.Entries...)
			return r
		}, "opening"},
		{"ambiguous envelope", func() journal.Recovery {
			r := own()
			r.Entries[0].Envelope.Ambiguity = `it states "payload" twice`
			return r
		}, "ambiguous"},
		{"stamp names another strategy", func() journal.Recovery {
			return verifiedRun(t, boostOf(t, "joint"), momentumVersion)
		}, "strategy version"},
		{"stamp does not decompose", func() journal.Recovery {
			return verifiedRun(t, boostOf(t, "joint"), "boost/1.6.0/test")
		}, "strategy version"},
		{"header names another strategy", func() journal.Recovery {
			r := own()
			r.Header = journal.NewLogHeader(r.Header.ConfigurationHash, momentumVersion)
			return r
		}, "header"},
		{"header names another configuration", func() journal.Recovery {
			r := own()
			r.Header = journal.NewLogHeader("sha256:other", boostVersion)
			return r
		}, "header"},
		{"empty header", func() journal.Recovery {
			r := own()
			r.Header = journal.LogHeader{}
			return r
		}, "header"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := restart.PreviousRun(c.run(), "joint", "run.log")
			if err == nil {
				t.Fatal("PreviousRun accepted the log")
			}
			if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "run.log") {
				t.Errorf("PreviousRun = %v; want it to name run.log and say %q", err, c.want)
			}
		})
	}
}

// TestPreviousRunVerifiesItsOpeningAgainstTheHashItRecords: an opening
// configuration is the log's configuration only if it is at a schema this
// build hashes, decodes strictly, hashes by ADR 0016's derivation to the
// configuration hash its envelope and header record, and validates at its
// recorded schema version; only then is its account compared. Anything else
// is refused for a person to act on, never inherited (fail closed, AGENTS.md;
// docs/manual/restart.md).
func TestPreviousRunVerifiesItsOpeningAgainstTheHashItRecords(t *testing.T) {
	joint := boostOf(t, "joint")
	hashOf := event.TargetWeightConfigurationHash
	// stamped records payload under hash at schema, with Boost stamps.
	stamped := func(payload []byte, schema uint32, hash string) journal.Recovery {
		return identityRun(payload, schema, hash, boostVersion)
	}
	// momentumStamped is stamped with Momentum stamps.
	momentumStamped := func(payload []byte, schema uint32, hash string) journal.Recovery {
		return identityRun(payload, schema, hash, momentumVersion)
	}
	mode := decodedConfiguration(t, boostConfiguration, func(c *event.TargetWeightConfigurationPayload) { c.Mode = event.TradingModeLive })
	exposure := decodedConfiguration(t, boostConfiguration, func(c *event.TargetWeightConfigurationPayload) { c.Limits.MaxExposure = 1.4 })
	buffer := decodedConfiguration(t, boostConfiguration, func(c *event.TargetWeightConfigurationPayload) { c.Execution.CashBufferFraction = new(0.0) })
	wholeShare := decodedConfiguration(t, momentumWholeShare, nil)
	fractional := decodedConfiguration(t, momentumFractional, nil)
	withField := func(raw []byte, key, value string) []byte {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		fields[key] = json.RawMessage(value)
		out, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	withExecution := func(cfg event.TargetWeightConfigurationPayload, key, value string) []byte {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encodedConfiguration(t, cfg), &fields); err != nil {
			t.Fatal(err)
		}
		fields["execution"] = withField(fields["execution"], key, value)
		out, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	identityOnly := []byte(`{"strategy_id":"boost","account_id":"joint"}`)
	var bare event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(identityOnly, &bare); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		run  journal.Recovery
		want string
	}{
		// Account A's payload under account B's configuration hash: the header
		// and stamps agree, the payload does not hash to them (ADR 0016).
		{"another account's hash", stamped(encodedConfiguration(t, joint), 7, hashOf(boostOf(t, "other"))), "not the configuration hash"},
		{"a hash over another mode", stamped(encodedConfiguration(t, joint), 7, hashOf(mode)), "not the configuration hash"},
		{"a hash over another limit", stamped(encodedConfiguration(t, joint), 7, hashOf(exposure)), "not the configuration hash"},
		{"a hash over a stated cash buffer", stamped(encodedConfiguration(t, joint), 7, hashOf(buffer)), "not the configuration hash"},
		{"schema 6", stamped(encodedConfiguration(t, joint), 6, hashOf(joint)), "schema version 6, for which this build derives no configuration hash"},
		{"schema 9", stamped(encodedConfiguration(t, joint), 9, hashOf(joint)), "schema version 9"},
		{"schema 0", stamped(encodedConfiguration(t, joint), 0, hashOf(joint)), "schema version 0"},
		{"fractional at schema 7", momentumStamped(encodedConfiguration(t, fractional), 7, hashOf(fractional)), "is not a valid configuration at schema version 7"},
		{"whole-share at schema 8", momentumStamped(encodedConfiguration(t, wholeShare), 8, hashOf(wholeShare)), "is not a valid configuration at schema version 8"},
		{"whole-share with a fractional increment", momentumStamped(withExecution(wholeShare, "fractional_increment", `"1"`), 7, hashOf(wholeShare)), "is not a valid configuration at schema version 7"},
		{"whole-share with rounding slack", momentumStamped(withExecution(wholeShare, "rounding_slack_per_order", `0.01`), 7, hashOf(wholeShare)), "is not a valid configuration at schema version 7"},
		{"a placeholder hash", stamped(encodedConfiguration(t, joint), 7, "sha256:cfg"), "not the configuration hash"},
		{"an uppercase hash", stamped(encodedConfiguration(t, joint), 7, "sha256:"+strings.ToUpper(strings.TrimPrefix(hashOf(joint), "sha256:"))), "not the configuration hash"},
		{"a hash without its prefix", stamped(encodedConfiguration(t, joint), 7, strings.TrimPrefix(hashOf(joint), "sha256:")), "not the configuration hash"},
		{"a padded account", stamped(withField(encodedConfiguration(t, joint), "account_id", `" joint"`), 7, hashOf(boostOf(t, " joint"))), "account_id"},
		{"an unpaired surrogate account", stamped(withField(encodedConfiguration(t, joint), "account_id", `"\ud800"`), 7, hashOf(boostOf(t, "\uFFFD"))), "account_id"},
		{"a replacement character account", stamped(withField(encodedConfiguration(t, joint), "account_id", `"jo\ufffdint"`), 7, hashOf(boostOf(t, "jo\uFFFDint"))), "account_id"},
		{"identity only, a full configuration's hash", stamped(identityOnly, 7, hashOf(joint)), "not the configuration hash"},
		{"identity only, its own hash", stamped(identityOnly, 7, hashOf(bare)), "is not a valid configuration at schema version 7"},
		{"an unknown field", stamped(withField(encodedConfiguration(t, joint), "extra", `1`), 7, hashOf(joint)), "does not decode strictly"},
		{"an unknown nested field", stamped(withField(encodedConfiguration(t, joint), "limits", `{"extra":1}`), 7, hashOf(joint)), "does not decode strictly"},
		{"a mode of the wrong type", stamped(withField(encodedConfiguration(t, joint), "mode", `5`), 7, hashOf(joint)), "does not decode strictly"},
		{"limits not an object", stamped(withField(encodedConfiguration(t, joint), "limits", `[]`), 7, hashOf(joint)), "does not decode strictly"},
		{"a case-variant nested alias with a changed value", stamped(withField(encodedConfiguration(t, joint), "limits",
			strings.Replace(mustField(t, encodedConfiguration(t, joint), "limits"), `"max_exposure":1.5`, `"MAX_EXPOSURE":1.4`, 1)), 7, hashOf(joint)), "not the configuration hash"},
	}
	// Another account's own verified log whose header names another
	// strategy version is refused for its header, not its account: only a
	// verified configuration is said to name another account.
	other := verifiedRun(t, boostOf(t, "other"), boostVersion)
	other.Header = journal.NewLogHeader(other.Header.ConfigurationHash, momentumVersion)
	cases = append(cases, struct {
		name string
		run  journal.Recovery
		want string
	}{"another account, header of another strategy", other, "does not match its header"})
	// A paper configuration naming a non-paper account, under its own hash,
	// is refused as invalid, not as another account.
	paper := decodedConfiguration(t, boostConfiguration, func(c *event.TargetWeightConfigurationPayload) { c.Mode, c.AccountID = event.TradingModePaper, "other" })
	cases = append(cases, struct {
		name string
		run  journal.Recovery
		want string
	}{"paper naming a non-paper account", stamped(encodedConfiguration(t, paper), 7, hashOf(paper)), "mode paper names account"})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := restart.PreviousRun(c.run, "joint", "run.log")
			if err == nil {
				t.Fatal("PreviousRun accepted the log")
			}
			if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "run.log") {
				t.Errorf("PreviousRun = %v; want it to name run.log and say %q", err, c.want)
			}
			if strings.Contains(err.Error(), `configuration names account "other"`) {
				t.Errorf("PreviousRun = %v; an unverified configuration was said to name another account", err)
			}
		})
	}
}

// TestPreviousRunAcceptsEachVerifiedShape: the engine's own record of each
// valid configuration shape is accepted, a stated zero cash buffer and the
// D7-F defaults (the rounding slack and the fractional increment) omitted or
// stated explicitly included (ADR 0016's derivation).
func TestPreviousRunAcceptsEachVerifiedShape(t *testing.T) {
	momentum := strings.Replace(boostVersion, "boost/", "momentum/", 1)
	for name, cfg := range map[string]event.TargetWeightConfigurationPayload{
		"whole-share":              decodedConfiguration(t, momentumWholeShare, nil),
		"fractional":               decodedConfiguration(t, momentumFractional, nil),
		"whole-share, zero buffer": decodedConfiguration(t, momentumWholeShare, func(c *event.TargetWeightConfigurationPayload) { c.Execution.CashBufferFraction = new(0.0) }),
		"fractional, defaults stated": decodedConfiguration(t, momentumFractional, func(c *event.TargetWeightConfigurationPayload) {
			slack := c.Execution.RoundingSlack()
			c.Execution.RoundingSlackPerOrder = &slack
		}),
		"fractional, increment omitted": decodedConfiguration(t, momentumFractional, func(c *event.TargetWeightConfigurationPayload) {
			c.Execution.FractionalIncrement = ""
		}),
		"fractional, default increment stated": decodedConfiguration(t, momentumFractional, func(c *event.TargetWeightConfigurationPayload) {
			c.Execution.FractionalIncrement = event.DefaultFractionalIncrement
		}),
	} {
		t.Run(name, func(t *testing.T) {
			strategy, err := restart.PreviousRun(verifiedRun(t, cfg, momentum), "joint", "run.log")
			if err != nil || strategy != event.TargetWeightStrategyMomentum {
				t.Fatalf("PreviousRun = %q, %v; want momentum, nil", strategy, err)
			}
		})
	}
}

// TestPreviousRunReadsACaseVariantAliasCanonically: encoding/json decodes a
// non-identity key case-insensitively, so a "Limits" alias under the hash of
// the configuration it decodes to is that configuration (docs/manual/restart.md,
// "A previous run of another account": identity keys exact, other keys case-insensitive; an identity
// alias is refused as missing).
func TestPreviousRunReadsACaseVariantAliasCanonically(t *testing.T) {
	joint := boostOf(t, "joint")
	raw := strings.Replace(string(encodedConfiguration(t, joint)), `"limits":`, `"Limits":`, 1)
	strategy, err := restart.PreviousRun(identityRun([]byte(raw), 7, event.TargetWeightConfigurationHash(joint), boostVersion), "joint", "run.log")
	if err != nil || strategy != event.TargetWeightStrategyBoost {
		t.Fatalf("PreviousRun = %q, %v; want boost, nil", strategy, err)
	}
}

// mustField is raw's top-level field key, as written.
func mustField(t *testing.T, raw []byte, key string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	return string(fields[key])
}
