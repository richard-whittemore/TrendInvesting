package journalquery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// item is one journal record the queries read, decoded. Record types the
// queries do not read are skipped; a type they do read at a schema version
// they do not know is an error, never a guess (ADR 0015).
//
// Exactly one payload pointer is set.
type item struct {
	journal string
	seq     uint64
	at      time.Time
	// recordedAt is when the record was written, which for a late report
	// can be long after the time it states.
	recordedAt time.Time
	// account is the account the record belongs to: its own, where the
	// payload names one, otherwise the journal's single account (see
	// attributeAccounts), otherwise empty.
	account string
	// recordedScale keeps totals presentation tied to selected declarations,
	// even when legacy arithmetic is upcast for replay (ADR 0026 D7-F).
	recordedScale int64

	fill      *fill
	planned   *event.OrderPlannedPayload
	released  *event.OrderReleasedPayload
	refused   *event.OrderRefusedPayload
	withheld  *event.SaleWithheldPayload
	skipped   *event.OrderSkippedPayload
	lifecycle *lifecycle
	retired   *event.OrderRetiredPayload
	engine    *event.EngineStatePayload
	snapshot  *event.AccountPositionsSnapshotPayload
	renamed   *event.InstrumentSymbolChangedPayload
	killed    *event.KillSwitchPayload
	cleared   *event.RebalanceClearedPayload
	approved  *event.OperatorRunApprovedPayload
	// split is a split corporate action, the engine's input, under its
	// envelope id splitID; cashInLieu is the reducer's decision applying a
	// split's cash in lieu to a Campaign (ADR 0023). Other corporate-action
	// kinds are skipped.
	split      *event.CorporateActionPayload
	splitID    string
	cashInLieu *event.CampaignCashInLieuPayload
	// delisted is the reducer's Delisting Exit: a Campaign closed with no
	// fill because its instrument stopped trading (ADR 0009). Exits for any
	// other reason follow the fill that moved the holding, and are skipped.
	delisted *event.CampaignExitedPayload
	// rejected is a report the engine marked refused (refusedReport).
	rejected *refusedReport
}

// refusedReport is a fill, an order status, a retirement or a clearance the
// engine marked refused (strategy.input.refused version 1): it counted
// nothing from it, so it is in no figure, never ends an order and clears
// nothing (docs/manual/engine.md, "A venue report the engine refuses").
// Exactly one payload pointer is set; reason is the engine's, masked.
type refusedReport struct {
	inputType, reason string
	fill              *fill
	lifecycle         *lifecycle
	retired           *event.OrderRetiredPayload
	cleared           *event.RebalanceClearedPayload
}

// instrument is the refused report's instrument, empty for a clearance.
func (r refusedReport) instrument() string {
	switch {
	case r.fill != nil:
		return r.fill.InstrumentID
	case r.lifecycle != nil:
		return r.lifecycle.InstrumentID
	case r.retired != nil:
		return r.retired.InstrumentID
	}
	return ""
}

// detail names the refused report, its type and the IDs it carries, with
// every account number in it masked:
// a refused report can name another account, in a decision ID
// (targets-decided:<account>:<time>) or a note as well as its reason
// (ADR 0028).
func (r refusedReport) detail() string { return maskAccounts(r.words()) }

// words names the refused report as recorded.
func (r refusedReport) words() string {
	switch {
	case r.fill != nil:
		orderID := "-"
		if r.fill.limit != nil {
			orderID = r.fill.limit.ClientOrderID
		}
		return fmt.Sprintf("%s: %s %s, fill_id=%s, client_order_id=%s", r.inputType, r.fill.Kind, event.FormatQuantity(r.fill.Quantity, r.fill.QuantityScale), r.fill.id(), orderID)
	case r.lifecycle != nil:
		return fmt.Sprintf("%s: %s, %s", r.inputType, r.lifecycle.Status, r.lifecycle.Note)
	case r.retired != nil:
		return fmt.Sprintf("%s: %s", r.inputType, r.retired.ClientOrderID)
	default:
		// A clearance: the one payload left.
		return fmt.Sprintf("%s: %s: %s", r.inputType, r.cleared.DecisionID, strings.Join(r.cleared.ClientOrderIDs, ";"))
	}
}

// asRefused is it, a report the engine marked refused for reason, moved out
// of every payload a view counts or lists as accepted.
func (it item) asRefused(inputType, reason string) item {
	it.rejected = &refusedReport{inputType: inputType, reason: reason, fill: it.fill, lifecycle: it.lifecycle, retired: it.retired, cleared: it.cleared}
	it.fill, it.lifecycle, it.retired, it.cleared = nil, nil, nil, nil
	return it
}

// accountColumn is the account a row prints for it. A report the engine
// refused can name another account than the journal's, so its account is
// masked as its reason is (docs/manual/engine.md, "A venue report the engine
// refuses"; ADR 0028).
func (it item) accountColumn() string {
	if it.rejected != nil {
		return maskAccounts(dash(it.account))
	}
	return dash(it.account)
}

// maskAccounts masks every IBKR account number in a recorded refusal's
// reason, keeping its last two characters so two accounts can still be told
// apart: a reason can name another account's number
// (docs/live-trading/lessons-2026-10.md L12; ADR 0028).
func maskAccounts(s string) string {
	return accountid.Replace(s, func(id string) string { return "<account …" + id[len(id)-2:] + ">" })
}

// fill is one execution in either fill version the queries read: a Turtle
// fill (version 4), whose Kind is entry, add, stop or exit, or a
// target-weight limit order's fill (versions 5 and 6, ADR 0026 D7-F), whose Kind is its
// side, buy or sell. Quantity is unsigned units at QuantityScale. Exactly one of
// turtle and limit holds the record as written.
type fill struct {
	InstrumentID  string
	Kind          string
	Quantity      int64
	QuantityScale int64
	Price         float64
	Commission    float64

	outcome, reason string
	// marked is whether an engine mark names this report, readable or
	// not: the report may be one it refused.
	marked bool

	turtle *event.FillPayload
	limit  *event.TargetWeightFillPayload
}

// lifecycle is one order state change in either lifecycle version: a Turtle
// stop order's (version 1), priced at its stop and noted with its tag, or a
// target-weight limit order's (version 2, ADR 0026), priced at its limit and
// noted with its client order id. Synthetic marks a dry-run engine's own
// report on an order it never sent (version 3), which is never an execution.
// Versions 4 and 5 carry the same distinction at fractional scale (ADR 0026 D7-F).
type lifecycle struct {
	InstrumentID, Status, Side, Note string
	Quantity                         int64
	QuantityScale                    int64
	Price                            float64
	Synthetic                        bool
}

type seenFill struct {
	seq     uint64
	payload fill
}

// decode reads j for every view but the fills table. A report the engine
// marked refused is read as a refusedReport, before redeliveries are
// collapsed, so a refused fill never stands as the first delivery of an
// execution the engine accepted. A mark that cannot be paired with its report
// refuses the journal: whether the engine counted a report is then not known
// (journal.Refusals; fail closed, AGENTS.md).
func decode(j Journal) ([]item, error) {
	return decodeRecords(j, false)
}

// decodeRecords is decode, or with fillsTable the fills table's reading: a
// marked fill keeps its row, with its outcome, and a mark that cannot be
// paired leaves every unmarked fill "not recorded" (docs/manual/journal-query.md). A
// refusal must never hide a later accepted delivery of the same fill ID.
func decodeRecords(j Journal, fillsTable bool) ([]item, error) {
	evidence := fillOutcomes(j)
	var items []item
	fills := map[string]seenFill{}
	splits := map[string]item{}
	delistings := map[string]item{}
	for i, record := range j.Records {
		env := record.Envelope
		it := item{journal: j.Name, seq: record.Sequence, at: env.EventTime, recordedAt: env.RecordedAt}
		var err error
		switch env.Type {
		case event.FillEventType:
			it.fill, err = readFill(env)
			if it.fill != nil && it.fill.limit != nil {
				it.at, it.account = it.fill.limit.FilledAt, it.fill.limit.AccountID
			} else if it.fill != nil {
				it.at = it.fill.turtle.FilledAt
			}
		case event.OrderPlannedEventType:
			it.planned = new(event.OrderPlannedPayload)
			err = read(env, event.OrderPlannedVersions(), it.planned)
			it.account = it.planned.AccountID
		case event.OrderReleasedEventType:
			// Version 2 adds the IRA cash figures and account-wide exposure
			// to version 1's fields, and version 3 the broker figures, so
			// one payload type reads all three.
			it.released = new(event.OrderReleasedPayload)
			err = read(env, event.OrderReleasedVersions(), it.released)
			it.account = it.released.AccountID
		case event.OrderRefusedEventType:
			it.refused = new(event.OrderRefusedPayload)
			err = read(env, event.OrderRefusedVersions(), it.refused)
			it.account = it.refused.AccountID
		case event.SaleWithheldEventType:
			it.withheld = new(event.SaleWithheldPayload)
			err = read(env, []uint32{event.SaleWithheldSchemaVersion}, it.withheld)
			it.account = it.withheld.AccountID
		case event.OrderSkippedEventType:
			it.skipped = new(event.OrderSkippedPayload)
			err = read(env, event.OrderSkippedVersions(), it.skipped)
			it.account = it.skipped.AccountID
		case event.OrderLifecycleEventType:
			it.lifecycle, it.account, err = readLifecycle(env)
		case event.OrderRetiredEventType:
			it.retired = new(event.OrderRetiredPayload)
			err = read(env, event.OrderRetiredVersions(), it.retired)
			it.at, it.account = it.retired.RetiredAt, it.retired.AccountID
		case event.InstrumentSymbolChangedEventType:
			it.renamed = new(event.InstrumentSymbolChangedPayload)
			err = read(env, []uint32{event.InstrumentSymbolChangedSchemaVersion}, it.renamed)
		case event.EngineStateEventType:
			it.engine = new(event.EngineStatePayload)
			err = read(env, event.EngineStateVersions(), it.engine)
		case event.KillSwitchEventType:
			it.killed = new(event.KillSwitchPayload)
			err = read(env, []uint32{event.KillSwitchSchemaVersion}, it.killed)
			it.at, it.account = it.killed.AsOf, it.killed.AccountID
		case event.RebalanceClearedEventType:
			it.cleared = new(event.RebalanceClearedPayload)
			err = read(env, []uint32{event.RebalanceClearedSchemaVersion}, it.cleared)
			it.at, it.account = it.cleared.AsOf, it.cleared.AccountID
		case event.OperatorRunApprovedEventType:
			// An approval is read at the version it was recorded at, version
			// 1 (no cash scope) included, by the rule every reader of a
			// recorded approval applies (ADR 0015).
			var p event.OperatorRunApprovedPayload
			if p, err = event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion); err != nil {
				err = fmt.Errorf("%s: %w", env.Type, err)
			}
			it.approved = &p
			it.at, it.account = it.approved.ApprovedAt, it.approved.AccountID
		case event.MarketCorporateActionEventType:
			var p event.CorporateActionPayload
			if p, err = event.UpcastCorporateActionPayload(env.SchemaVersion, env.Payload); err != nil {
				err = fmt.Errorf("%s: %w", env.Type, err)
			} else if p.Kind != event.CorporateActionKindSplit {
				continue
			}
			it.split, it.splitID = &p, env.ID
			it.at = p.EffectiveAt
		case event.CampaignCashInLieuEventType:
			it.cashInLieu = new(event.CampaignCashInLieuPayload)
			err = read(env, []uint32{event.CampaignCashInLieuSchemaVersion}, it.cashInLieu)
			it.at = it.cashInLieu.EffectiveAt
		case event.CampaignExitedEventType:
			// Only a Delisting Exit moves a holding without a fill, so only
			// it is read; it is read at the version this build knows, and
			// any other version is refused rather than guessed (ADR 0015).
			var exit struct {
				Reason string `json:"reason"`
			}
			if err = json.Unmarshal(env.Payload, &exit); err == nil {
				if exit.Reason != event.ExitReasonDelisting {
					continue
				}
				it.delisted = new(event.CampaignExitedPayload)
				err = read(env, []uint32{event.CampaignExitedSchemaVersion}, it.delisted)
				it.at = it.delisted.ExitedAt
			} else {
				err = fmt.Errorf("decode %s: %w", env.Type, err)
			}
		case event.AccountSnapshotEventType:
			// Version 2 (equity and cash) carries no positions and is not
			// read here. Positions and cash may use whole or fractional
			// quantities (ADR 0026 D7-F); readSnapshot checks their scale.
			if env.SchemaVersion == event.AccountSnapshotSchemaVersion {
				continue
			}
			it.snapshot, err = readSnapshot(env)
			if it.snapshot != nil {
				it.account = it.snapshot.AccountID
			}
		case event.InputRefusedEventType:
			// A refusal, or a processing failure, is read with its report
			// (fillOutcomes); any other version is refused (ADR 0015).
			if env.SchemaVersion == event.InputRefusedSchemaVersion || env.SchemaVersion == event.InputProcessingFailedVersion {
				continue
			}
			err = fmt.Errorf("%s at schema version %d, which this build does not read (it reads %v)", env.Type, env.SchemaVersion, []uint32{event.InputRefusedSchemaVersion, event.InputProcessingFailedVersion})
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: record %d: %w", j.Name, record.Sequence, err)
		}
		if mark, marked := evidence.marks[i]; marked && !fillsTable && mark.Damaged == nil {
			items = append(items, it.asRefused(env.Type, maskAccounts(mark.Reason)))
			continue
		}
		if it.split != nil {
			// One corporate action is one fact under its envelope id: a
			// redelivery is applied once, and the id stating another fact
			// is refused (ADR 0019, "Explained means"). Sameness is the
			// engine gate's: one instant in any offset, every other field
			// equal.
			if first, dup := splits[it.splitID]; dup {
				a, b := *first.split, *it.split
				same := a.EffectiveAt.Equal(b.EffectiveAt)
				a.EffectiveAt, b.EffectiveAt = time.Time{}, time.Time{}
				if !same || a != b {
					return nil, fmt.Errorf("%s: record %d: corporate action %q conflicts with record %d, which used the same id for another split", j.Name, record.Sequence, it.splitID, first.seq)
				}
				continue
			}
			splits[it.splitID] = it
		}
		if it.delisted != nil {
			// A Campaign exits once (ADR 0009): a redelivery of its Delisting
			// Exit closes nothing more, and the Campaign stated closing
			// another way is refused. One instant is the same in any offset.
			if first, dup := delistings[it.delisted.CampaignID]; dup {
				a, b := *first.delisted, *it.delisted
				same := a.ExitedAt.Equal(b.ExitedAt)
				a.ExitedAt, b.ExitedAt = time.Time{}, time.Time{}
				if !same || a != b {
					return nil, fmt.Errorf("%s: record %d: the delisting exit of campaign %q conflicts with record %d, which closed the same campaign differently", j.Name, record.Sequence, it.delisted.CampaignID, first.seq)
				}
				continue
			}
			delistings[it.delisted.CampaignID] = it
		}
		if it.fill != nil {
			it.fill.outcome = "not recorded"
			if mark, marked := evidence.marks[i]; marked {
				it.fill.marked = true
				if mark.Damaged == nil {
					it.fill.outcome, it.fill.reason = "refused", maskAccounts(mark.Reason)
				}
				items = append(items, it)
				continue
			}
			if evidence.recorded && record.Kind == journal.KindInput && it.fill.limit != nil {
				it.fill.outcome = "accepted"
			}

			// A repeated delivery of one fill is one execution (the reducer
			// ignores it too); the same id with different content is refused.
			if first, dup := fills[it.fill.id()]; dup {
				if !sameFill(first.payload, *it.fill) {
					return nil, fmt.Errorf("%s: record %d: fill %q conflicts with record %d, which used the same fill id differently", j.Name, record.Sequence, it.fill.id(), first.seq)
				}
				continue
			}
			fills[it.fill.id()] = seenFill{seq: record.Sequence, payload: *it.fill}
		}
		items = append(items, it)
	}
	// A damaged mark outranks a processing failure: with one, whether the
	// engine counted any report is not known, so nothing says it counted
	// one (journal.Refusals; fail closed, AGENTS.md).
	// A processing failure says a person must investigate the log's state
	// (event.InputProcessingFailedPayload), so fills too refuses a file
	// holding one beside a damaged mark (fail closed, AGENTS.md).
	if evidence.unpaired != nil && (!fillsTable || evidence.failureMarked) {
		return nil, fmt.Errorf("%s: the engine's refusal mark cannot be paired with its report, so whether the engine counted the report is not known: %w", j.Name, evidence.unpaired)
	}
	if evidence.unpaired == nil && evidence.failed != nil {
		return nil, fmt.Errorf("%s: %w; its records are not the whole of what the engine held, so no figure is made from them: read the journal's own lines (docs/manual/engine.md, \"A report counted before the engine failed\")", j.Name, evidence.failed)
	}
	attributeAccounts(items)
	return items, nil
}

// attributeAccounts gives a record that names no account (a fill, an order
// lifecycle change, an engine-state change) the journal's account, when the
// journal's other records name exactly one. With none or several it leaves
// them unattributed rather than guessing.
func attributeAccounts(items []item) {
	seen := namedAccounts(items)
	if len(seen) != 1 {
		return
	}
	var only string
	for account := range seen {
		only = account
	}
	for i := range items {
		if items[i].account == "" {
			items[i].account = only
		}
	}
}

// namedAccounts is the set of accounts the records themselves name. It is the
// one rule for how many accounts a journal has: attribution and the fill
// replay both read it. A report the engine refused is left out: the engine
// refuses one for naming another account (docs/manual/engine.md, "A venue
// report the engine refuses"), which does not make that account the
// journal's.
func namedAccounts(items []item) map[string]bool {
	seen := map[string]bool{}
	for _, it := range items {
		if it.account != "" && it.rejected == nil {
			seen[it.account] = true
		}
	}
	return seen
}

// versioned is a payload whose rules depend on its schema version. It asks for
// ValidateSchema alone, as the engine's own decoding does, so a payload is
// refused here wherever the engine refuses it (ADR 0015).
type versioned interface {
	ValidateSchema(schemaVersion uint32) error
}

func read(env event.Envelope, schemas []uint32, into any) error {
	known := false
	for _, s := range schemas {
		known = known || env.SchemaVersion == s
	}
	if !known {
		return fmt.Errorf("%s at schema version %d, which this build does not read (it reads %v)", env.Type, env.SchemaVersion, schemas)
	}
	if err := json.Unmarshal(env.Payload, into); err != nil {
		return fmt.Errorf("decode %s: %w", env.Type, err)
	}
	// Legacy payloads without quantity metadata must still refuse it (ADR 0015).
	var units struct {
		QuantityScale int64 `json:"quantity_scale"`
	}
	if err := json.Unmarshal(env.Payload, &units); err != nil {
		return err
	}
	if _, ok := into.(versioned); !ok && units.QuantityScale != 0 {
		return fmt.Errorf("%s: quantity_scale is not supported at this version", env.Type)
	}
	// Chain verification does not check payload values, and a journal keeps
	// rejected inputs, so a record is validated before it can move a figure.
	// A payload whose fields depend on its version is checked against the
	// version it was recorded at, so a record carrying a later version's
	// field is refused (ADR 0015).
	if v, ok := into.(versioned); ok {
		if err := v.ValidateSchema(env.SchemaVersion); err != nil {
			return fmt.Errorf("%s: %w", env.Type, err)
		}
		return nil
	}
	if v, ok := into.(interface{ Validate() error }); ok {
		if err := v.Validate(); err != nil {
			return fmt.Errorf("%s: %w", env.Type, err)
		}
	}
	return nil
}

// readFill decodes Turtle and whole or fractional target-weight fills
// (ADR 0026 D7-F); unknown versions or mismatched scales are refused.
func readFill(env event.Envelope) (*fill, error) {
	if slices.Contains(event.TargetWeightFillVersions(), env.SchemaVersion) {
		p := new(event.TargetWeightFillPayload)
		if err := read(env, event.TargetWeightFillVersions(), p); err != nil {
			return nil, err
		}
		return &fill{InstrumentID: p.InstrumentID, Kind: p.Side, Quantity: p.Quantity, QuantityScale: p.QuantityScale, Price: p.Price, Commission: p.Commission, limit: p}, nil
	}
	p := new(event.FillPayload)
	if err := read(env, []uint32{event.FillSchemaVersion}, p); err != nil {
		return nil, err
	}
	return &fill{InstrumentID: p.InstrumentID, Kind: p.Kind, Quantity: p.Quantity, Price: p.Price, Commission: p.Commission, turtle: p}, nil
}

// readLifecycle decodes an order state change of any version, with the
// account a limit order's change names; any other version is refused. A
// limit order's versions 2/4 are venue reports and 3/5 synthetic reports,
// and each is refused at the other's version.
func readLifecycle(env event.Envelope) (*lifecycle, string, error) {
	limit := event.LimitOrderLifecycleVersions()
	if slices.Contains(limit, env.SchemaVersion) {
		p := new(event.LimitOrderLifecyclePayload)
		if err := read(env, limit, p); err != nil {
			return nil, "", err
		}
		return &lifecycle{InstrumentID: p.InstrumentID, Status: p.Status, Side: p.Side, Note: p.ClientOrderID, Quantity: p.Quantity, QuantityScale: p.QuantityScale, Price: p.LimitPrice, Synthetic: p.Synthetic}, p.AccountID, nil
	}
	p := new(event.OrderLifecyclePayload)
	if err := read(env, append([]uint32{event.OrderLifecycleSchemaVersion}, limit...), p); err != nil {
		return nil, "", err
	}
	return &lifecycle{InstrumentID: p.InstrumentID, Status: p.Status, Note: p.Tag, Quantity: p.Quantity, Price: p.StopPrice}, "", nil
}

// readSnapshot decodes whole or fractional positions, with or without cash
// (ADR 0026 D7-F). Cash is not reported; the declared scale is validated.
func readSnapshot(env event.Envelope) (*event.AccountPositionsSnapshotPayload, error) {
	if slices.Contains(event.AccountCashSnapshotVersions(), env.SchemaVersion) {
		p := new(event.AccountCashSnapshotPayload)
		if err := read(env, event.AccountCashSnapshotVersions(), p); err != nil {
			return nil, err
		}
		return &p.AccountPositionsSnapshotPayload, nil
	}
	p := new(event.AccountPositionsSnapshotPayload)
	if err := read(env, event.AccountPositionsSnapshotVersions(), p); err != nil {
		return nil, err
	}
	return p, nil
}

func (f fill) id() string {
	if f.limit != nil {
		return f.limit.FillID
	}
	return f.turtle.FillID
}

// sameFill reports whether two deliveries state one execution. Two Turtle
// fills follow the reducer's rules (strategy.acceptedFillState.matches): an
// absent and an empty unit_ids list are the same. For either version one
// instant is the same however its offset is written, and every other field
// is compared exactly. Fills of different versions are never the same.
func sameFill(x, y fill) bool {
	switch {
	case x.limit != nil && y.limit != nil:
		return x.limit.SameExecution(*y.limit)
	case x.turtle != nil && y.turtle != nil:
		a, b := *x.turtle, *y.turtle
		a.FilledAt, b.FilledAt = a.FilledAt.UTC(), b.FilledAt.UTC()
		if len(a.UnitIDs) == 0 {
			a.UnitIDs = nil
		}
		if len(b.UnitIDs) == 0 {
			b.UnitIDs = nil
		}
		return reflect.DeepEqual(a, b)
	}
	return false
}

// decodeAggregations validates account scale histories before filtering
// (ADR 0015), then upcasts legacy fills and snapshots for accounts that later
// declare fractional units, with overflow and negative holdings refused
// (ADR 0026, Amendment 2026-10-30, D7-F). Reverse transitions are refused.
func decodeAggregations(journals []Journal) ([][]item, error) {
	decoded := make([][]item, 0, len(journals))
	scales := map[string]int64{}
	for _, j := range journals {
		for _, record := range j.Records {
			// Unknown inputs are skipped, but malformed quantity metadata is refused
			// rather than interpreted as a whole-share declaration (ADR 0015).
			if trimmed := bytes.TrimLeft(record.Envelope.Payload, " \t\r\n"); len(trimmed) == 0 || trimmed[0] != '{' {
				continue
			}
			var units struct {
				AccountID     string `json:"account_id"`
				QuantityScale int64  `json:"quantity_scale"`
			}
			if err := json.Unmarshal(record.Envelope.Payload, &units); err != nil {
				return nil, fmt.Errorf("%s: record %d: %w", j.Name, record.Sequence, err)
			}
			if units.QuantityScale != 0 && units.QuantityScale != event.FractionalQuantityScale {
				return nil, fmt.Errorf("%s: record %d: account %q: unsupported quantity scale %d", j.Name, record.Sequence, dash(units.AccountID), units.QuantityScale)
			}
			// The skipped equity-and-cash schema has no share units (ADR 0015).
			if record.Envelope.Type == event.AccountSnapshotEventType && record.Envelope.SchemaVersion == event.AccountSnapshotSchemaVersion && units.QuantityScale != 0 {
				return nil, fmt.Errorf("%s: record %d: %s: quantity_scale is not supported at this version", j.Name, record.Sequence, record.Envelope.Type)
			}
		}
		items, err := decode(j)
		if err != nil {
			return nil, err
		}
		// A transition is forward-only within one run's journal (ADR 0026, D7-F
		// amendment: legacy whole-share records are upcast, never the reverse).
		// Each journal is a run of its own, so the order is judged per journal;
		// across journals an account's common scale is the highest it declared.
		journalScales := map[string]int64{}
		for i := range items {
			it := &items[i]
			scale, quantity := it.quantityScale()
			if !quantity {
				continue
			}
			it.recordedScale = scale
			if previous, seen := journalScales[it.account]; seen && previous != scale && previous != 0 {
				return nil, fmt.Errorf("%s: record %d: account %q has mixed quantity scales: %d and %d; fractional quantities cannot precede whole shares", j.Name, it.seq, it.accountColumn(), previous, scale)
			}
			journalScales[it.account] = scale
			if scale > scales[it.account] {
				scales[it.account] = scale
			}
		}
		decoded = append(decoded, items)
	}
	for _, items := range decoded {
		for _, it := range items {
			if it.recordedScale == 0 && scales[it.account] == event.FractionalQuantityScale {
				if err := it.upcastQuantities(); err != nil {
					return nil, fmt.Errorf("%s: record %d: account %q: %w", it.journal, it.seq, dash(it.account), err)
				}
			}
		}
	}
	return decoded, nil
}

// upcastQuantities converts decoded legacy arithmetic to exact ticks, including
// baseline holdings (ADR 0026, Amendment 2026-10-30, D7-F). Recorded payloads
// remain untouched; these pointers belong to decode's private copies.
func (it item) upcastQuantities() error {
	var quantities []*int64
	var scale *int64
	switch {
	case it.fill != nil:
		quantities, scale = []*int64{&it.fill.Quantity}, &it.fill.QuantityScale
	case it.snapshot != nil:
		scale = &it.snapshot.QuantityScale
		for i := range it.snapshot.Positions {
			quantities = append(quantities, &it.snapshot.Positions[i].Quantity)
		}
	case it.cashInLieu != nil:
		// Its figures are whole engine shares; the decision states no scale.
		c := it.cashInLieu
		quantities, scale = []*int64{&c.QuantityBefore, &c.QuantityAfter, &c.EngineSharesLost}, new(int64)
	default:
		return nil
	}
	for _, q := range quantities {
		if *q < 0 || *q > math.MaxInt64/event.FractionalQuantityScale {
			return fmt.Errorf("cannot upcast whole-share quantity %d to nonnegative ticks (negative quantity or int64 overflow)", *q)
		}
	}
	for _, q := range quantities {
		*q *= event.FractionalQuantityScale
	}
	*scale = event.FractionalQuantityScale
	return nil
}

// quantityScale identifies records declaring share units (ADR 0026 D7-F).
// Records without quantities do not declare a whole-share account.
func (it item) quantityScale() (int64, bool) {
	switch {
	case it.fill != nil:
		return it.fill.QuantityScale, true
	case it.snapshot != nil:
		return it.snapshot.QuantityScale, true
	case it.planned != nil:
		return it.planned.QuantityScale, true
	case it.released != nil:
		return it.released.QuantityScale, true
	case it.refused != nil:
		return it.refused.QuantityScale, true
	case it.lifecycle != nil:
		return it.lifecycle.QuantityScale, true
	case it.retired != nil:
		return it.retired.QuantityScale, true
	case it.skipped != nil:
		return it.skipped.QuantityScale, true
	case it.cashInLieu != nil:
		// A cash-in-lieu decision counts whole engine shares (ADR 0023).
		return 0, true
	case it.rejected != nil:
		// A refused report is in no figure, but its quantities still
		// declare its account's scale (ADR 0026, D7-F).
		r := it.rejected
		return item{fill: r.fill, lifecycle: r.lifecycle, retired: r.retired}.quantityScale()
	default:
		return 0, false
	}
}
