package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/parity"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// runLimits checks each named run's orders against the limits of one
// deployed engine configuration (ADR 0026, point 7, item 4):
//
//	parity limits -config trad-ira.config IRA_PARITY=orders.json ...
//
// The configuration's strategy says which export the runs are: an IRA run's
// for momentum, a Boost run's for boost. It returns false when any order is
// refused or cannot be evaluated, and an error when an input cannot be read.
func runLimits(args []string, stdout, stderr io.Writer) (bool, error) {
	var config string
	flags := flag.NewFlagSet("parity limits", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&config, "config", "", "FILE: the engine configuration whose limits the orders are checked against")
	if err := flags.Parse(args); err != nil {
		return false, err
	}
	if config == "" {
		return false, errors.New("limits: no -config")
	}
	raw, err := os.ReadFile(config)
	if err != nil {
		return false, fmt.Errorf("limits: %w", err)
	}
	cfg, err := targetweight.LoadConfiguration(config, raw)
	if err != nil {
		return false, fmt.Errorf("limits: %s: %w", config, err)
	}
	var runs named
	for _, arg := range flags.Args() {
		if err := runs.set(arg); err != nil {
			return false, fmt.Errorf("limits: %w", err)
		}
	}
	if len(runs.names) == 0 {
		return false, errors.New("limits: nothing to check: name a run, NAME=FILE")
	}
	var reports []parity.LimitReport
	for _, name := range runs.names {
		report, err := checkLimits(cfg, name, runs.values[name])
		if err != nil {
			return false, fmt.Errorf("limits: %s: %w", name, err)
		}
		reports = append(reports, report)
	}
	pass, overall := true, "PASS"
	for _, r := range reports {
		if !r.Pass() {
			pass, overall = false, "FAIL"
		}
		if _, err := fmt.Fprintf(stdout, "%s\n", r.Markdown()); err != nil {
			return false, err
		}
	}
	if _, err := fmt.Fprintf(stdout, "**Overall: %s**\n", overall); err != nil {
		return false, err
	}
	return pass, nil
}

// exports names the run each logging template's tag prefix belongs to.
var exports = []struct{ prefix, run string }{
	{boostPrefix, "a Boost run's"}, {iraPrefix, "an IRA run's"}, {momentumPrefix, "a momentum run's"},
	{glidePrefix, "a glide-path run's"}, {lotPrefix, "a minimum-lot run's"},
}

// checkLimits reads one run's orders, as cfg's strategy exports them, and
// checks them. An export of another kind of run is refused by name.
func checkLimits(cfg event.TargetWeightConfigurationPayload, name, path string) (parity.LimitReport, error) {
	prefix := iraPrefix
	if cfg.StrategyID == event.TargetWeightStrategyBoost {
		prefix = boostPrefix
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return parity.LimitReport{}, err
	}
	orders, err := parity.DecodeOrders(raw)
	if err != nil {
		return parity.LimitReport{}, err
	}
	for _, o := range orders {
		for _, e := range exports {
			if e.prefix != prefix && strings.HasPrefix(o.Tag, e.prefix) {
				return parity.LimitReport{}, fmt.Errorf("the orders are %s (%s), and the configuration's strategy is %s, checked on %s export",
					e.run, strings.TrimSpace(e.prefix), cfg.StrategyID, strings.TrimSpace(prefix))
			}
		}
	}
	tags, _, err := taggedIn(raw, path, prefix)
	if err != nil {
		return parity.LimitReport{}, err
	}
	if cfg.StrategyID == event.TargetWeightStrategyBoost {
		chunks, err := decodeAll(tags, parity.DecodeBoost)
		if err != nil {
			return parity.LimitReport{}, err
		}
		return parity.CheckBoostLimits(cfg, name, slices.Concat(chunks...), orders)
	}
	months, err := decodeAll(tags, parity.DecodeIRA)
	if err != nil {
		return parity.LimitReport{}, err
	}
	if err := parity.CheckIRASizing(name, months); err != nil {
		return parity.LimitReport{}, err
	}
	return parity.CheckIRALimits(cfg, name, months, orders)
}
