package journalquery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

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
	line    int // nonzero for every record in a file with a refusal mark
	at      time.Time
	// recordedAt is when the record was written, which for a late report
	// can be long after the time it states.
	recordedAt time.Time
	// account is the account the record belongs to: its own, where the
	// payload names one, otherwise the journal's single account (see
	// attributeAccounts), otherwise empty.
	account string
	// accountUnknown is a refused observation whose input states no one
	// account_id the query can read; every account filter keeps it, since
	// it may be any account's (fail closed, AGENTS.md;
	// docs/manual/journal-query.md, "Refused reports").
	accountUnknown bool
	// recordedScale keeps totals presentation tied to selected declarations,
	// even when legacy arithmetic is upcast for replay (ADR 0026 D7-F).
	recordedScale int64
	// markedRefused is whether the engine's paired mark refuses this
	// report. fills keeps the report's payload to list it, so rejected
	// alone does not say it was refused there.
	markedRefused bool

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

// refusedReport records a version 1 refusal (docs/manual/journal-query.md).
// The query excludes it from figures, order endings
// and clearances even under rules 1.43.0, which also marked reports counted
// before a failure (docs/manual/engine.md, "A report counted before the engine failed").
// A refused broker snapshot or reconciliation carries no payload here.
// Every other refusal sets exactly one payload pointer.
type refusedReport struct {
	fill      *fill
	lifecycle *lifecycle
	retired   *event.OrderRetiredPayload
	cleared   *event.RebalanceClearedPayload
}

// instrument is the refused report's instrument, empty for a clearance. It
// selects rows; it is never printed.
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

// withheld replaces recorded values throughout a file with a refusal mark
// (docs/manual/journal-query.md, "Refused reports"; ADR 0028).
const withheld = "(withheld)"

// position locates a record before decoding or filtering it. A marked file
// uses file lines throughout (docs/manual/journal-query.md, "Refused reports").
func (j Journal) position(i int) item {
	it := item{journal: j.Name, seq: j.Records[i].Sequence}
	if j.markedLines != nil {
		it.line = j.markedLines[i]
	}
	return it
}

// problem reports only fixed wording and a location for a marked file.
// Detail may quote any recorded value (docs/manual/journal-query.md, "Refused reports"),
// so in any other file its account numbers are masked
// (docs/live-trading/lessons-2026-10.md L12).
func (it item) problem(summary string, detail error) error {
	if it.line != 0 {
		return fmt.Errorf("%s: line %d: %s %s", it.journal, it.line, summary, withheld)
	}
	return withheldError{fmt.Sprintf("%s: record %d: %s", it.journal, it.seq, maskAccounts(detail.Error())), detail}
}

// asRefused excludes the report from every payload counted as accepted
// (docs/manual/engine.md, "A venue report the engine refuses").
func (it item) asRefused() item {
	it.rejected = &refusedReport{fill: it.fill, lifecycle: it.lifecycle, retired: it.retired, cleared: it.cleared}
	it.fill, it.lifecycle, it.retired, it.cleared = nil, nil, nil, nil
	return it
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

	outcome string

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

// misplacedFill identifies a target-weight execution recorded outside an
// input (docs/manual/engine.md, "A venue report the engine refuses").
func misplacedFill(r *journal.Record) bool {
	return r.Kind != journal.KindInput && r.Envelope.Type == event.FillEventType &&
		slices.Contains(event.TargetWeightFillVersions(), r.Envelope.SchemaVersion)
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
	evidence, err := fillOutcomes(j)
	if err != nil {
		return nil, err
	}
	var items []item
	fills := map[string]seenFill{}
	splits := map[string]item{}
	delistings := map[string]item{}
	input := -1
	for i, record := range j.Records {
		env := record.Envelope
		it := j.position(i)
		if record.Kind == journal.KindInput {
			input = i
		}
		// A line or envelope stating a key twice verified on the copy the
		// decoder kept, so what it records is ambiguous (ADR 0015, fail
		// closed; event.Envelope.Ambiguity).
		if env.Ambiguity != "" {
			return nil, it.problem("ambiguous record", errors.New(env.Ambiguity))
		}
		it.at, it.recordedAt = env.EventTime, env.RecordedAt
		var err error
		switch env.Type {
		case event.FillEventType:
			if misplacedFill(&record) {
				return nil, fmt.Errorf("%s: line %d: target-weight fill must be an input", j.Name, it.line)
			}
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
			if err = refuseRepeatedKeys(env.Payload, env.Type); err != nil {
				break
			}
			if p, err = event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion); err != nil {
				err = fmt.Errorf("%s: %w", env.Type, err)
			}
			it.approved = &p
			it.at, it.account = it.approved.ApprovedAt, it.approved.AccountID
		case event.MarketCorporateActionEventType:
			var p event.CorporateActionPayload
			// Whether it is a split is read from the payload, so a key
			// stated twice is refused before that is decided (ADR 0015).
			if err = refuseRepeatedKeys(env.Payload, env.Type); err != nil {
				break
			}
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
			if err = refuseRepeatedKeys(env.Payload, env.Type); err != nil {
				break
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
			// (fillOutcomes); any other version is refused (ADR 0015). A
			// mark grouped as a decision names its input's line too, as
			// every mark diagnostic does (docs/manual/journal-query.md,
			// "Refused reports").
			if env.SchemaVersion == event.InputRefusedSchemaVersion || env.SchemaVersion == event.InputProcessingFailedVersion {
				continue
			}
			if record.Kind == journal.KindDecision && input >= 0 {
				return nil, fmt.Errorf("%s: line %d: unsupported refusal mark schema version after input line %d", j.Name, it.line, j.position(input).line)
			}
			return nil, fmt.Errorf("%s: line %d: unsupported refusal mark schema version", j.Name, it.line)
		case event.BrokerSnapshotEventType, event.ReconciliationEventType:
			if mark, marked := evidence.marks[i]; fillsTable || !marked || mark.Damaged != nil {
				continue
			}
			// The engine can refuse an observation for naming another
			// account, so it is that account's, never the journal's.
			it.account = observedAccount(env.Payload)
			it.accountUnknown = it.account == ""
		default:
			continue
		}
		if err != nil {
			return nil, it.problem("invalid record payload", err)
		}
		if mark, marked := evidence.marks[i]; marked && mark.Damaged == nil {
			it.markedRefused = true
			if !fillsTable {
				items = append(items, it.asRefused())
				continue
			}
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
					return nil, it.problem("conflicting split", fmt.Errorf("corporate action %q conflicts with record %d, which used the same id for another split", it.splitID, first.seq))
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
					return nil, it.problem("conflicting delisting exit", fmt.Errorf("the delisting exit of campaign %q conflicts with record %d, which closed the same campaign differently", it.delisted.CampaignID, first.seq))
				}
				continue
			}
			delistings[it.delisted.CampaignID] = it
		}
		if it.fill != nil {
			it.fill.outcome = "not recorded"
			if mark, marked := evidence.marks[i]; marked {
				if mark.Damaged == nil {
					it.fill.outcome = "refused"
				}
				items = append(items, it)
				continue
			}
			if evidence.recorded && it.fill.limit != nil {
				it.fill.outcome = "accepted"
			}

			// A repeated delivery of one fill is one execution (the reducer
			// ignores it too); the same id with different content is refused.
			if first, dup := fills[it.fill.id()]; dup {
				if !sameFill(first.payload, *it.fill) {
					return nil, it.problem("conflicting fill", fmt.Errorf("fill %q conflicts with record %d, which used the same fill id differently", it.fill.id(), first.seq))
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
// them unattributed rather than guessing. A refused observation whose account
// cannot be read is never given it: it stays unknown, and every account
// filter keeps it (docs/manual/journal-query.md, "Refused reports").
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
		if items[i].account == "" && !items[i].accountUnknown {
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
		if it.account != "" && it.rejected == nil && !it.markedRefused {
			seen[it.account] = true
		}
	}
	return seen
}

// observedAccount is the account_id a refused broker snapshot or
// reconciliation names, read without validating the rest of its payload,
// which the engine refused. It is empty unless the payload is a well-formed
// object stating account_id exactly once, in any letter case (encoding/json
// matches keys so), as a non-empty string: any other account, and a payload
// that does not read, is ambiguous evidence (ADR 0015, fail closed).
func observedAccount(payload []byte) string {
	d := json.NewDecoder(bytes.NewReader(payload))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return ""
	}
	var account string
	found := false
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return ""
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return ""
		}
		if key, _ := k.(string); !strings.EqualFold(key, "account_id") {
			continue
		}
		if found || json.Unmarshal(value, &account) != nil {
			return ""
		}
		found = true
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return ""
	}
	return account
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
	// encoding/json keeps the last of two copies of a key, matched in any
	// letter case, so a payload stating a field twice would be read by
	// whichever came last: it is ambiguous evidence and is refused (ADR
	// 0015, fail closed).
	if err := refuseRepeatedKeys(env.Payload, env.Type); err != nil {
		return err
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
// A field stated twice is refused by read.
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
		for i, record := range j.Records {
			it := j.position(i)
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
				return nil, it.problem("invalid quantity metadata", err)
			}
			// The decoder keeps the last of two copies in any case, so a
			// repeated scale is ambiguous and refused (ADR 0015).
			if n := countKey(record.Envelope.Payload, "quantity_scale"); n > 1 {
				return nil, it.problem("invalid quantity metadata", fmt.Errorf("%s: quantity_scale is stated %d times", record.Envelope.Type, n))
			}
			if units.QuantityScale != 0 && units.QuantityScale != event.FractionalQuantityScale {
				return nil, it.problem("unsupported quantity scale", fmt.Errorf("account %q: unsupported quantity scale %d", dash(units.AccountID), units.QuantityScale))
			}
			// The skipped equity-and-cash schema has no share units (ADR 0015).
			if record.Envelope.Type == event.AccountSnapshotEventType && record.Envelope.SchemaVersion == event.AccountSnapshotSchemaVersion && units.QuantityScale != 0 {
				return nil, it.problem("unsupported quantity scale", fmt.Errorf("%s: quantity_scale is not supported at this version", record.Envelope.Type))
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
				return nil, it.problem("mixed quantity scales", fmt.Errorf("account %q has mixed quantity scales: %d and %d; fractional quantities cannot precede whole shares", dash(it.account), previous, scale))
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
					return nil, it.problem("cannot upcast whole-share quantity", fmt.Errorf("account %q: %w", dash(it.account), err))
				}
			}
		}
	}
	return decoded, nil
}

// refuseRepeatedKeys refuses payload, valid JSON, when any object in it, at
// any depth and inside arrays too, states a key twice in any letter case:
// encoding/json keeps the last copy, so the evidence is ambiguous (ADR 0015,
// fail closed). A payload is valid JSON because its line decoded.
func refuseRepeatedKeys(payload []byte, what string) error {
	d := json.NewDecoder(bytes.NewReader(payload))
	if err := repeatedKeyIn(d); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// repeatedKeyIn reads one value from d and reports the first key an object
// in it states twice.
func repeatedKeyIn(d *json.Decoder) error {
	t, _ := d.Token()
	switch t {
	case json.Delim('{'):
		seen := map[string]string{}
		for d.More() {
			k, _ := d.Token()
			key, _ := k.(string)
			folded := foldKey(key)
			if earlier, ok := seen[folded]; ok {
				return fmt.Errorf("key %q is stated more than once (first as %q); a duplicated key is ambiguous evidence", key, earlier)
			}
			seen[folded] = key
			if err := repeatedKeyIn(d); err != nil {
				return err
			}
		}
		_, _ = d.Token()
	case json.Delim('['):
		for d.More() {
			if err := repeatedKeyIn(d); err != nil {
				return err
			}
		}
		_, _ = d.Token()
	}
	return nil
}

// foldKey is one spelling shared by exactly the keys strings.EqualFold holds
// equal to key: each rune becomes the least rune of its unicode.SimpleFold
// orbit, the simple case folding EqualFold compares by. Looking a key up by
// it keeps the repeated-key check linear in an object's keys (ADR 0015).
func foldKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		b.WriteRune(least)
	}
	return b.String()
}

// countKey is how many top-level keys of payload, valid JSON, match key in
// any letter case, as encoding/json matches them.
func countKey(payload []byte, key string) int {
	n := 0
	for _, k := range topLevelKeys(payload) {
		if strings.EqualFold(k, key) {
			n++
		}
	}
	return n
}

// quoteEscape is one escape sequence strconv.Quote, and so %q, writes for a
// character it will not print as itself.
var quoteEscape = regexp.MustCompile(`\\(?:[abfnrtv\\"']|x[0-9a-f]{2}|u[0-9a-f]{4}|U[0-9a-f]{8})`)

// maskAccounts replaces every IBKR account number in s, as internal/accountid
// finds them, with a mask keeping its last two characters
// (docs/live-trading/lessons-2026-10.md L12). A quoted id may begin with an
// escape such as \t or \u200b, whose letters and digits would join the number
// into one longer token, so each escape divides the text like punctuation. Text
// printed unquoted may hold a backslash that begins no escape, so the whole
// text is masked first and the escapes divide only the result: dividing can
// add masks, never remove one, and no number escapes the mask whatever the
// recorded text holds. The first mask can also take an escape that is itself
// shaped like a number (%q writes U+10027 as \U00010027, shown as
// \<account …27>), so an error can name an account the record does not hold;
// that reveals nothing.
func maskAccounts(s string) string {
	mask := func(t string) string {
		return accountid.Replace(t, func(id string) string { return "<account …" + id[len(id)-2:] + ">" })
	}
	s = mask(s)
	var b strings.Builder
	at := 0
	for _, loc := range quoteEscape.FindAllStringIndex(s, -1) {
		b.WriteString(mask(s[at:loc[0]]))
		b.WriteString(s[loc[0]:loc[1]])
		at = loc[1]
	}
	b.WriteString(mask(s[at:]))
	return b.String()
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
