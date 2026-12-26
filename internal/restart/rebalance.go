package restart

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// configurationInput returns the log's first target-weight configuration
// input, the one its run opened with (ADR 0027), and false when it holds
// none. Each reader decodes only the fields it needs from it, so a reading
// does not depend on the running build accepting the rest.
func configurationInput(entries []journal.Entry) (event.Envelope, bool) {
	for _, entry := range entries {
		if entry.Kind == journal.KindInput && entry.Envelope.Type == event.TargetWeightConfigurationEventType {
			return entry.Envelope, true
		}
	}
	return event.Envelope{}, false
}

// readConfiguration decodes fields, a pointer to a struct of the fields
// wanted, from the log's configuration input and returns that input's ID. It
// refuses a log with none or one that does not decode into them as damaged
// (cannotReadBack).
func readConfiguration(entries []journal.Entry, logName string, fields any) (string, error) {
	env, ok := configurationInput(entries)
	if !ok {
		return "", cannotReadBack(logName, errors.New("it holds no target-weight configuration input"))
	}
	if err := json.Unmarshal(env.Payload, fields); err != nil {
		return "", cannotReadBack(logName, fmt.Errorf("decode its configuration input %s: %w", env.ID, err))
	}
	return env.ID, nil
}

// IsMomentumLog reports whether entries were recorded by a momentum run:
// its configuration input names strategy_id "momentum" (ADR 0026, point 6).
// A log with no target-weight configuration, a Boost or a Turtle one, is
// not.
func IsMomentumLog(entries []journal.Entry) bool {
	strategy, err := logStrategy(entries, "")
	return err == nil && strategy == event.TargetWeightStrategyMomentum
}

// logAccount returns the account a log's configuration input names,
// refusing a log with none or one whose account cannot be read back.
func logAccount(entries []journal.Entry, logName string) (string, error) {
	var cfg struct {
		AccountID string `json:"account_id"`
	}
	id, err := readConfiguration(entries, logName, &cfg)
	if err != nil {
		return "", err
	}
	if cfg.AccountID == "" {
		return "", cannotReadBack(logName, fmt.Errorf("its configuration input %s names no account", id))
	}
	return cfg.AccountID, nil
}

// readRecord decodes a decision record recovery reads, refusing one at a
// schema version this build does not read, or one that does not decode or
// validate at its version (ADR 0015), so a null or empty record is never
// read as one that names nothing.
func readRecord[T interface{ ValidateSchema(uint32) error }](env event.Envelope, versions []uint32, logName string) (T, error) {
	p, err := decodeRecord[T](env, versions)
	if err != nil {
		return p, cannotReadBack(logName, err)
	}
	return p, nil
}

// decodeRecord is readRecord's reading, its refusal not yet worded for the
// read-back that refuses it.
func decodeRecord[T interface{ ValidateSchema(uint32) error }](env event.Envelope, versions []uint32) (T, error) {
	var p T
	if !slices.Contains(versions, env.SchemaVersion) {
		return p, fmt.Errorf("%s %s is at schema version %d, not one of %v this build reads", env.Type, env.ID, env.SchemaVersion, versions)
	}
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return p, fmt.Errorf("decode %s: %w", env.ID, err)
	}
	if err := p.ValidateSchema(env.SchemaVersion); err != nil {
		return p, fmt.Errorf("%s: %w", env.ID, err)
	}
	return p, nil
}

// logStrategy returns the strategy a log's configuration input names,
// refusing a log with no configuration input, or one that does not decode or
// names none, as damaged ("cannot be read back"), never as another
// strategy's.
func logStrategy(entries []journal.Entry, logName string) (string, error) {
	var kind struct {
		StrategyID string `json:"strategy_id"`
	}
	id, err := readConfiguration(entries, logName, &kind)
	if err != nil {
		return "", err
	}
	if kind.StrategyID == "" {
		return "", cannotReadBack(logName, fmt.Errorf("its configuration input %s names no strategy", id))
	}
	return kind.StrategyID, nil
}

// acceptanceOutsideMomentum refuses a log whose configuration is not
// Momentum's but which records an approval acceptance, a decision only a
// Momentum run makes (ADR 0027, note of 2026-10-28). Its wording names no
// rebalance, which a Boost log does not have.
func acceptanceOutsideMomentum(logName, id string) error {
	return fmt.Errorf("engine: %s cannot be read back: %s records an approval acceptance but the configuration does not establish Momentum (ADR 0027)", logName, id)
}

// readAcceptance checks the IRA's sole acceptance against the configured
// account and the approval in its input group (ADR 0027, note of 2026-10-28).
// Read both at their recorded schemas (ADR 0015). The decision remains the
// source of the carried rebalance. Last, it must have been caused by that
// approval input, and the input must carry config's configuration hash as
// recorded, never recomputed, so a log an older build wrote still reads
// (docs/manual/restart.md, "The IRA records which approval it accepted").
// These two run after every other check so each earlier refusal keeps its
// text. An empty hash equals an empty hash: a log recovered from disk
// cannot hold one (the journal validates every envelope).
func readAcceptance(env event.Envelope, input journal.Entry, config event.Envelope, accountID, logName string, alreadyAccepted bool) (*event.RebalanceInProgress, *event.OperatorRunApprovedPayload, error) {
	if alreadyAccepted {
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s is a second approval acceptance", env.ID))
	}
	p, err := event.DecodeRunApprovalAccepted(env.Payload, env.SchemaVersion)
	if err != nil {
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s: %w", env.ID, err))
	}
	if p.AccountID != accountID {
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s accepts an approval for account %q, but the log is %q's", env.ID, p.AccountID, accountID))
	}
	in := input.Envelope
	if input.Kind != journal.KindInput || in.Type != event.OperatorRunApprovedEventType ||
		in.ID != p.ApprovalID || in.Sequence != p.ApprovalSequence {
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s accepts %s at input sequence %d outside that approval's group", env.ID, p.ApprovalID, p.ApprovalSequence))
	}
	approval, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
	switch {
	case err != nil:
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s accepted %s: %w", env.ID, in.ID, err))
	case approval.AccountID != p.AccountID:
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s names account %q but approval %s is for account %q", env.ID, p.AccountID, in.ID, approval.AccountID))
	case approval.Momentum == nil:
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s names Boost-shaped approval %s with no momentum state", env.ID, in.ID))
	case !sameRebalance(approval.Momentum.RebalanceInProgress, p.RebalanceInProgress):
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s and approval %s disagree on the rebalance in progress", env.ID, in.ID))
	case env.CausationID != in.ID:
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s was caused by input %q, not approval %s it accepts", env.ID, env.CausationID, in.ID))
	case in.ConfigurationHash != config.ConfigurationHash:
		return nil, nil, cannotReadBack(logName, fmt.Errorf("%s accepts approval %s whose configuration hash %s is not configuration input %s's %s", env.ID, in.ID, in.ConfigurationHash, config.ID, config.ConfigurationHash))
	}
	return p.RebalanceInProgress, &approval, nil
}

// acceptedApprovalIndex finds the input named by the IRA's acceptance in
// its own input group. A refused input is committed too, so its contents
// cannot establish the inherited incident (ADR 0027, note of 2026-10-28).
func acceptedApprovalIndex(entries []journal.Entry, logName string) (int, *event.OperatorRunApprovedPayload, error) {
	account, err := logAccount(entries, logName)
	if err != nil {
		return -1, nil, err
	}
	config, _ := configurationInput(entries) // logAccount refused a log with none
	input, accepted := 0, -1
	var approval *event.OperatorRunApprovedPayload
	var offered string
	for i, entry := range entries {
		if entry.Kind == journal.KindInput {
			input = i
			if entry.Envelope.Type == event.OperatorRunApprovedEventType {
				offered = entry.Envelope.ID
			}
			continue
		}
		env := entry.Envelope
		if entry.Kind != journal.KindDecision || env.Type != event.RunApprovalAcceptedEventType {
			continue
		}
		_, approval, err = readAcceptance(env, entries[input], config, account, logName, accepted >= 0)
		if err != nil {
			return -1, nil, err
		}
		accepted = input
	}
	if accepted < 0 && offered != "" {
		return -1, nil, cannotReadBack(logName, fmt.Errorf("its run refused its approval %s and %w", offered, errAcceptedNone))
	}
	return accepted, approval, nil
}

// errAcceptedNone marks a log whose run was given an approval and accepted
// none, so FollowChain can give restart.md's remedy for that refusal
// (docs/manual/restart.md, "the rebalance in progress of ... cannot be read
// back").
var errAcceptedNone = errors.New("accepted none")

// cannotReadBack is RebalanceAtEnd's refusal of a log it cannot read: fail
// closed, never no rebalance in progress (AGENTS.md).
func cannotReadBack(logName string, err error) error {
	return fmt.Errorf("engine: the rebalance in progress of %s cannot be read back: %w", logName, err)
}

// RebalanceAtEnd returns the rebalance a momentum log ends with in progress,
// for the account its configuration input names, or nil when none is (ADR
// 0026, point 5: "Every planned, released and sent order, and the IRA phase
// (sells sent, buys pending)"). It reads only what the log records, so it
// is the same under any build (ADR 0027 refuses to recompute a run under
// another build's rules), with one exception, which only makes it stricter:
// IBKR's listings are read from every broker snapshot of the account that
// decodes, marked refused or not, by the listing rules of the log's
// strategy as this build knows them: Momentum's (ADR 0026, points 2 and 5,
// notes of 2026-12-24), any other's those of 1.47.0. So for a log
// of rules before 1.47.0 an order a snapshot listed and its run then
// retired, unmarked, is read here as working, not retired; where that
// leaves orders of two rebalances working, the log is refused for a person,
// naming that order, never read as either rebalance alone (fail closed,
// AGENTS.md):
//
//   - the rebalance the run carried in is the one its sole
//     strategy.run.approval-accepted decision states: the run records one
//     only for the approval it accepted, so an approval input it refused,
//     wherever it stands, counts for nothing (the log commits a refused
//     approval with no mark of the refusal);
//   - the orders are the run's own risk.order.released decisions and its
//     dry-run synthetic reports, and IBKR's listings, the venue's lifecycle
//     reports and fills, the retirements and the owner's clearances it was
//     sent, read by the rule the momentum run applies (event.OrderReports),
//     so a report or clearance that rule refuses is not taken as read here
//     either. The reporter reads the venue's reports, retirements and
//     clearances by the same rule, but not IBKR's listings, so it can show
//     as retired an order a listing keeps working here. Nor is one the log
//     marks as refused (journal.Refusals) taken as read, as one only the
//     run's risk gate refused: its order is as working here as the run held
//     it (docs/manual/engine.md, "When two sells carry one IBKR order ID").
//     A log of rules before 1.43.0 marks none, so there a report only the
//     gate refused is still read;
//   - a carried rebalance, whose orders the run never released, stays in
//     progress until a clearance names it and exactly its orders, as the run
//     reads one (momentumRun.applyCleared).
//
// A record it must read and cannot decode or validate refuses, naming
// logName: "cannot be read back", never nil. So does a refusal mark
// recorded as an input, wherever it stands, whatever the log's strategy
// (checkAnyMarkAsInput).
func RebalanceAtEnd(entries []journal.Entry, logName string) (*event.RebalanceInProgress, error) {
	r, _, err := rebalanceOfAccount(entries, logName)
	return r, err
}

// rebalanceOfAccount is RebalanceAtEnd, with the account the log's
// configuration names.
func rebalanceOfAccount(entries []journal.Entry, logName string) (*event.RebalanceInProgress, string, error) {
	accountID, err := logAccount(entries, logName)
	if err != nil {
		return nil, "", err
	}
	config, _ := configurationInput(entries) // logAccount refused a log with none
	if err := checkAnyMarkAsInput(entries, logName); err != nil {
		return nil, "", err
	}
	reports := event.NewOrderReports()
	decided := map[string]event.TargetsDecidedPayload{}
	var carried *event.RebalanceInProgress
	var input int
	// refused names an approval input the run was given while it had
	// accepted none, which therefore refused it; "" when there is none.
	refused, accepted := "", false
	// refusedPrevious is the previous log the refused approval names: "" for
	// a first run's, nil when it names none it can be read for.
	var refusedPrevious *string
	refusals := journal.Refusals(entries)
	// unretired names each order whose retirement the log records unmarked,
	// so its run read it, but which a venue record earlier in the log names,
	// so it is not read here: a run of rules before 1.47.0 retired an order
	// an IBKR listing had named (ADR 0026, point 2, note of 2026-12-24).
	unretired := map[string]bool{}
	// Only a log whose configuration reads cleanly as Boost's keeps the
	// listing rule of 1.47.0; any other, its strategy missing, unreadable or
	// unknown, is read by Momentum's stricter rule, so an unread strategy
	// never loosens the check (ADR 0026, points 2 and 5, notes of
	// 2026-12-24). An approval acceptance still needs a log that reads as
	// Momentum's.
	strategy, strategyErr := logStrategy(entries, logName)
	momentum := strategyErr == nil && strategy == event.TargetWeightStrategyMomentum
	boostListings := strategyErr == nil && strategy == event.TargetWeightStrategyBoost
	for i, entry := range entries {
		env := entry.Envelope
		refusal, marked := refusals[i]
		if refusal.Damaged != nil {
			return nil, "", cannotReadBack(logName, refusal.Damaged)
		}
		if entry.Kind == journal.KindDecision {
			switch env.Type {
			case event.RunApprovalAcceptedEventType:
				if !momentum {
					return nil, "", acceptanceOutsideMomentum(logName, env.ID)
				}
				carried, _, err = readAcceptance(env, entries[input], config, accountID, logName, accepted)
				if err != nil {
					return nil, "", err
				}
				accepted, refused = true, ""
			case event.TargetsDecidedEventType:
				p, err := readRecord[event.TargetsDecidedPayload](env, event.TargetsDecidedVersions(), logName)
				if err != nil {
					return nil, "", err
				}
				decided[env.ID] = p
			case event.OrderReleasedEventType:
				p, err := readRecord[event.OrderReleasedPayload](env, event.OrderReleasedVersions(), logName)
				if err != nil {
					return nil, "", err
				}
				if p.AccountID == accountID {
					reports.Release(p)
				}
			case event.OrderLifecycleEventType:
				// A dry-run's synthetic report on an order it never sent.
				p, err := readRecord[event.LimitOrderLifecyclePayload](env, []uint32{event.OrderLifecycleSyntheticVersion, event.OrderLifecycleFractionalSyntheticVersion}, logName)
				if err != nil {
					return nil, "", err
				}
				_, _ = reports.Lifecycle(p)
			}
			continue
		}
		if entry.Kind == journal.KindInput {
			input = i
		}
		if env.Type == event.OperatorRunApprovedEventType && !accepted {
			// Its own group records no acceptance unless the next record is
			// one, which clears it (above). Whatever account it names, or
			// fails to name, and whether or not it decodes: the run had
			// accepted no approval, so its state is not known from the log.
			// Its previous log is evidence of the way back only when it reads
			// as an approval of this log's own account; any other gives both.
			refused, refusedPrevious = env.ID, nil
			if p, err := event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion); err == nil && p.AccountID == accountID {
				refusedPrevious = &p.PreviousLog
			}
		}
		// Check even unmarked historical snapshots before learning any
		// row. In a Momentum log only preceding releases in this log can
		// explain a tw- ID (ADR 0026, points 2 and 5, notes of 2026-12-24),
		// and so in any log not read as Boost's; a Boost log read here
		// keeps the listing rule of 1.47.0 (event.OrderReports'
		// CheckListings), which refuses, as the engine's Boost rule of
		// 1.53.0 does, a listing of an order the log retired as never sent,
		// even one left unmarked by a stop before its mark (ADR 0026, note
		// of 2026-12-26; keep strategies separate, AGENTS.md).
		if env.Type == event.BrokerSnapshotEventType {
			var p event.BrokerSnapshotPayload
			if json.Unmarshal(env.Payload, &p) == nil && p.AccountID == accountID {
				if !boostListings {
					if err := targetweight.CheckMomentumListings(reports, p, env.Payload); err != nil {
						return nil, "", cannotReadBack(logName, fmt.Errorf("broker snapshot %s %w. No run starts from this log: leave the log unchanged and open an issue (docs/manual/momentum.md, \"IBKR lists an order, and its retirement\")", env.ID, err))
					}
				} else if err := reports.CheckListings(p); err != nil {
					return nil, "", cannotReadBack(logName, fmt.Errorf("broker snapshot %s %w. No run starts from this log: leave the log unchanged and open an issue (docs/manual/boost.md, \"IBKR lists a retired order\")", env.ID, err))
				}
				reports.LearnListings(p)
			}
		}
		// The venue's reports, retirements and clearances the run was sent;
		// one the run refused, by its mark or by the same rule here, is read
		// as nothing, but that a refused report still names its order, whose
		// retirement the run then refuses (event.OrderReports' Refused).
		if marked {
			reports.Refused(env)
			continue
		}
		switch env.Type {
		case event.OrderLifecycleEventType:
			var p event.LimitOrderLifecyclePayload
			if json.Unmarshal(env.Payload, &p) == nil && slices.Contains(event.LimitOrderLifecycleInputVersions(), env.SchemaVersion) && p.ValidateSchema(env.SchemaVersion) == nil && p.AccountID == accountID {
				if _, err := reports.Lifecycle(p); err == nil {
					continue
				}
			}
			reports.Refused(env)
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			if json.Unmarshal(env.Payload, &p) == nil && slices.Contains(event.TargetWeightFillVersions(), env.SchemaVersion) && p.ValidateSchema(env.SchemaVersion) == nil && p.AccountID == accountID {
				if _, _, err := reports.Fill(p); err == nil {
					continue
				}
			}
			reports.Refused(env)
		case event.OrderRetiredEventType:
			var p event.OrderRetiredPayload
			if json.Unmarshal(env.Payload, &p) == nil && slices.Contains(event.OrderRetiredVersions(), env.SchemaVersion) && p.ValidateSchema(env.SchemaVersion) == nil && p.AccountID == accountID {
				if _, err := reports.Retire(p); err != nil {
					if o, ok := reports.Order(p.ClientOrderID); ok && o.Venue && !o.Terminal {
						unretired[p.ClientOrderID] = true
					}
				}
			}
		case event.RebalanceClearedEventType:
			var p event.RebalanceClearedPayload
			if json.Unmarshal(env.Payload, &p) != nil || env.SchemaVersion != event.RebalanceClearedSchemaVersion || p.Validate() != nil || p.AccountID != accountID {
				continue
			}
			if carried != nil {
				if p.DecisionID == carried.DecisionID && slices.Equal(p.ClientOrderIDs, carried.ClientOrderIDs) {
					carried = nil
				}
				continue
			}
			_ = reports.Clear(p)
		}
	}
	if refused != "" {
		// The run refused the only approval it was given: the rebalance that
		// approval named is not known to be carried, nor to be ended, so the
		// state in force is the run's before it, or, for an account's first
		// run, none was ever carried (ADR 0026, point 5).
		next := "approve the run before it, or, if it was the account's first run, start again as a first run with `operator approve -first-run -strategy momentum`"
		switch {
		case refusedPrevious != nil && *refusedPrevious == "":
			next = "it was the account's first run, so start again as a first run with `operator approve -first-run -strategy momentum`"
		case refusedPrevious != nil:
			next = fmt.Sprintf("approve the run before it, %s", *refusedPrevious)
		}
		return nil, "", cannotReadBack(logName, fmt.Errorf("its run refused its approval %s and accepted none: move %s, unchanged, into the quarantine folder beside it, then %s (docs/runbooks/durable-log.md, \"An unrecoverable log\")", refused, logName, next))
	}
	if carried != nil {
		return carried, accountID, nil
	}
	working := reports.Working()
	if len(working) == 0 {
		return nil, accountID, nil
	}
	// Every order not terminal is the rebalance in progress's: a momentum
	// run plans a new rebalance only once every order is terminal.
	first, _ := reports.Order(working[0])
	tag := first.Released.Tag
	phase := event.RebalancePhaseBuysWorking
	for _, id := range working {
		o, _ := reports.Order(id)
		if o.Released.Tag != tag {
			for _, w := range working {
				if unretired[w] {
					return nil, "", cannotReadBack(logName, fmt.Errorf("it ends with orders of two rebalances not terminal, %s and %s, because its run retired order %s as never sent though a venue record earlier in the log names it, as rules before 1.47.0 did when IBKR had listed it; read by the rule of 1.47.0 that order is still working. "+
						"Settle order %s at IBKR (check it and cancel it there), keep the run stopped, leave the log unchanged and open an issue: no run starts from this log (docs/manual/momentum.md, \"IBKR lists an order, and its retirement\")", tag, o.Released.Tag, w, w))
				}
			}
			return nil, "", cannotReadBack(logName, fmt.Errorf("it ends with orders of two rebalances not terminal, %s and %s, which a momentum run never leaves", tag, o.Released.Tag))
		}
		if o.Released.Side == event.OrderSideSell {
			phase = event.RebalancePhaseSellsWorking
		}
	}
	decision, ok := decided[tag]
	if !ok {
		return nil, "", cannotReadBack(logName, fmt.Errorf("it holds orders of %s not terminal but not that decision", tag))
	}
	return &event.RebalanceInProgress{DecisionID: tag, DecisionTime: decision.DecisionTime, Phase: phase, ClientOrderIDs: working}, accountID, nil
}

// CheckBoostListings refuses a Boost log, naming logName, that holds a
// broker snapshot of its account listing, by account, client order ID and
// instrument, an order the log released and then retired as never sent,
// whether or not the run marked that snapshot refused: a stop before the
// mark leaves the listing unmarked. So a fresh run is never approved past a
// listing the engine refuses (ADR 0026, note of 2026-12-26; fail closed,
// AGENTS.md). It reads the log's releases, a recovered decision's retired
// orders (ADR 0026, point 5), its venue lifecycle reports, fills,
// retirements and refusal marks, and every broker snapshot's account and
// rows, refusing a release, a recovered decision or a snapshot's rows that
// do not decode, and a snapshot it cannot fully read: one at a schema
// version this build does not read (ADR 0015), a null payload, one naming
// no account, or one stating no open orders (absent or null) without
// marking them unreadable (ADR 0026, clarification of 2026-12-26). A
// snapshot listing no open order ([]) is read as listing none. Unlike the
// engine, which restores retired orders only from a recovered decision it
// accepted and under its configured instrument, it reads every recovered
// decision, marked refused or not, and restores each retired order as
// released and retired under that decision's own account and instrument:
// that only refuses more (fail closed, AGENTS.md). A retirement the rule of
// 1.47.0 refuses (of an order a venue record names) is read as not retired.
// Each row is matched on the account of the release it names, so a log
// whose own account is unread is still checked; a damaged mark is left to
// the reads that refuse it. It does not check the log's strategy: call it
// only for a Boost log.
func CheckBoostListings(entries []journal.Entry, logName string) error {
	reports := event.NewOrderReports()
	refusals := journal.Refusals(entries)
	for i, entry := range entries {
		env := entry.Envelope
		_, marked := refusals[i]
		if entry.Kind == journal.KindDecision {
			if env.Type == event.OrderReleasedEventType {
				p, err := decodeRecord[event.OrderReleasedPayload](env, event.OrderReleasedVersions())
				if err != nil {
					return boostCannotReadBack(logName, err)
				}
				reports.Release(p)
			}
			continue
		}
		switch env.Type {
		case event.TargetsDecidedEventType:
			p, err := decodeRecord[event.TargetsDecidedPayload](env, event.TargetsDecidedVersions())
			if err != nil {
				return boostCannotReadBack(logName, err)
			}
			for _, r := range p.Boost.RetiredOrders {
				reports.Release(event.OrderReleasedPayload{AccountID: p.AccountID, ClientOrderID: r.ClientOrderID, InstrumentID: p.Boost.InstrumentID,
					Side: r.Side, Quantity: r.Released, LimitPrice: r.LimitPrice})
				if o, ok := reports.Order(r.ClientOrderID); ok {
					o.Terminal, o.Retired = true, true
				}
			}
			continue
		case event.BrokerSnapshotEventType:
			// Only the account and the rows' identities are read, so a
			// field of the wrong type elsewhere hides no row. A snapshot
			// this build cannot fully read refuses, since it may list a
			// retired order (fail closed, AGENTS.md): one at a schema
			// version it does not read (ADR 0015), a null payload, no
			// account, or account or rows that do not decode, or open
			// orders absent or null while not marked unreadable, as the
			// engine's own validation of the snapshot refuses.
			var listing struct {
				AccountID  string   `json:"account_id"`
				Unreadable []string `json:"unreadable"`
				OpenOrders []struct {
					ClientOrderID string `json:"client_order_id"`
					InstrumentID  string `json:"instrument_id"`
				} `json:"open_orders"`
			}
			var unread error
			switch {
			case !slices.Contains(event.BrokerSnapshotVersions(), env.SchemaVersion):
				unread = fmt.Errorf("is at schema version %d, not one of %v this build reads", env.SchemaVersion, event.BrokerSnapshotVersions())
			case bytes.Equal(bytes.TrimSpace(env.Payload), []byte("null")):
				unread = errors.New("has a null payload")
			default:
				if err := json.Unmarshal(env.Payload, &listing); err != nil {
					unread = fmt.Errorf("does not decode (%w)", err)
				} else if listing.AccountID == "" {
					unread = errors.New("names no account")
				} else if listing.OpenOrders == nil && !slices.Contains(listing.Unreadable, event.BrokerComponentOpenOrders) {
					unread = errors.New("states no open orders and does not mark them unreadable")
				}
			}
			if unread != nil {
				return boostCannotReadBack(logName, fmt.Errorf("broker snapshot %s %w, so it may list an order retired as never sent. No run starts from this log: leave the log unchanged and open an issue (docs/manual/boost.md, \"IBKR lists a retired order\")", env.ID, unread))
			}
			for _, row := range listing.OpenOrders {
				o, ok := reports.Order(row.ClientOrderID)
				if ok && row.ClientOrderID != "" && o.Retired && o.Released.AccountID == listing.AccountID && o.Released.InstrumentID == row.InstrumentID {
					return boostCannotReadBack(logName, fmt.Errorf("broker snapshot %s lists order %s, which was retired as never sent: IBKR holds it, so the retirement was wrong. Keep the run stopped, check the order at IBKR and cancel it there; no run starts from this log: leave the log unchanged and open an issue (docs/manual/boost.md, \"IBKR lists a retired order\")", env.ID, row.ClientOrderID))
				}
			}
			var p event.BrokerSnapshotPayload
			if json.Unmarshal(env.Payload, &p) == nil {
				reports.LearnListings(p)
			}
		}
		if marked {
			reports.Refused(env)
			continue
		}
		switch env.Type {
		case event.OrderLifecycleEventType:
			var p event.LimitOrderLifecyclePayload
			if json.Unmarshal(env.Payload, &p) == nil && slices.Contains(event.LimitOrderLifecycleInputVersions(), env.SchemaVersion) && p.ValidateSchema(env.SchemaVersion) == nil {
				if _, err := reports.Lifecycle(p); err == nil {
					continue
				}
			}
			reports.Refused(env)
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			if json.Unmarshal(env.Payload, &p) == nil && slices.Contains(event.TargetWeightFillVersions(), env.SchemaVersion) && p.ValidateSchema(env.SchemaVersion) == nil {
				if _, _, err := reports.Fill(p); err == nil {
					continue
				}
			}
			reports.Refused(env)
		case event.OrderRetiredEventType:
			var p event.OrderRetiredPayload
			if json.Unmarshal(env.Payload, &p) == nil && slices.Contains(event.OrderRetiredVersions(), env.SchemaVersion) && p.ValidateSchema(env.SchemaVersion) == nil {
				_, _ = reports.Retire(p)
			}
		}
	}
	return nil
}

// boostCannotReadBack is CheckBoostListings' refusal of a log. Its wording
// names no rebalance, which a Boost log does not have.
func boostCannotReadBack(logName string, err error) error {
	return fmt.Errorf("engine: %s cannot be read back: %w", logName, err)
}

// CheckRebalanceInProgress refuses an IRA approval whose rebalance in
// progress is not the one the approved log ends with (RebalanceAtEnd):
// naming one the log does not hold in progress, or stating none where one
// is, since a fresh run sends nothing for a rebalance in progress until the
// owner clears it (ADR 0026, point 5). A Boost-shaped approval, which states
// no momentum state, is refused for a momentum log. logName names the
// approved log in a refusal.
func CheckRebalanceInProgress(entries []journal.Entry, approval event.OperatorRunApprovedPayload, logName string) error {
	strategy, err := logStrategy(entries, logName)
	if err != nil {
		return err
	}
	if strategy != event.TargetWeightStrategyMomentum {
		return fmt.Errorf("engine: %s is not a momentum run's log: its configuration names strategy %q, so it is not this IRA's run; set it aside, unchanged, if it does not belong in this folder (docs/runbooks/durable-log.md, \"An unrecoverable log\")", logName, strategy)
	}
	if approval.Momentum == nil {
		return fmt.Errorf("engine: %s is a momentum run's, but the approval is Boost-shaped: it states Boost's latch and no rebalance in progress; approve it with `operator approve -log %s`, which states the rebalance in progress or none (ADR 0026, point 5)", logName, logName)
	}
	want, account, err := rebalanceOfAccount(entries, logName)
	switch {
	case err != nil:
		return err
	case approval.AccountID != account:
		return fmt.Errorf("engine: the approval is for account %q, but %s is the run of %q", approval.AccountID, logName, account)
	}
	stated := approval.Momentum.RebalanceInProgress
	switch {
	case want == nil && stated == nil:
		return nil
	case want == nil:
		return fmt.Errorf("engine: the approval names rebalance %s with orders %v in progress, but %s ends with no rebalance in progress, so a run approved with it would hold for a rebalance it cannot find (ADR 0026, point 5)", stated.DecisionID, stated.ClientOrderIDs, logName)
	case stated == nil:
		return fmt.Errorf("engine: %s ends mid-rebalance (%s, %s, orders %v not terminal), but the approval states none in progress: a fresh run sends nothing for that rebalance until the owner clears it (ADR 0026, point 5), so approve it as `operator approve` writes it", logName, want.DecisionID, want.Phase, want.ClientOrderIDs)
	case !sameRebalance(stated, want):
		return fmt.Errorf("engine: the approval names rebalance %s (%s, orders %v), but %s ends with %s (%s, orders %v) in progress: the approval's is a rebalance it cannot find (ADR 0026, point 5)", stated.DecisionID, stated.Phase, stated.ClientOrderIDs, logName, want.DecisionID, want.Phase, want.ClientOrderIDs)
	}
	return nil
}

// sameRebalance compares the decision, phase and all nonterminal orders
// an IRA must carry across a restart (ADR 0027, note of 2026-10-28).
func sameRebalance(a, b *event.RebalanceInProgress) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.DecisionID == b.DecisionID && a.DecisionTime.Equal(b.DecisionTime) &&
		a.Phase == b.Phase && slices.Equal(a.ClientOrderIDs, b.ClientOrderIDs)
}
