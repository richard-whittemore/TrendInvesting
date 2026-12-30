package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// The Python handoff runs these tests with its own temporary directory
// so it calls the real executable on the very files checked here.
var fixtures = flag.String("fixtures", "", "temporary directory for the adapter tests")

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	check(t, err)
	return b
}

// switchState models a dry start engaged at input 2 and a release at 3
// (ADR 0030 §§1–2, ADR 0026 point 3). No prices or broker observations.
func switchState(cfg event.TargetWeightConfigurationPayload, configID string, in event.Envelope) event.AccountStatePayload {
	p := event.AccountStatePayload{
		AccountID: cfg.AccountID, StrategyID: cfg.StrategyID,
		InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{},
		Fills: []event.StateFill{}, Sales: []event.StateSale{},
		Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{},
		Standing: []event.StateStanding{{
			AccountID: cfg.AccountID, State: "normal", MarginLevel: "clear",
			ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{},
			ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{},
			KillSwitchInputID: &in.ID,
		}},
	}
	if cfg.StrategyID == "boost" {
		p.Strategy.Boost = &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
	} else {
		p.Strategy.Momentum = &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}
		p.Releases = []event.StateRelease{}
		p.CashAccount = []event.StateCashAccount{}
		if in.Sequence == 2 {
			p.CashAccount = append(p.CashAccount, event.StateCashAccount{AccountID: cfg.AccountID, CashRule: cfg.Execution.CashRule})
		}
	}
	if in.Sequence == 3 {
		p.PreviousStateID = new("account-state:2")
		return p
	}
	p.Start = &event.StateStart{ConfigurationInputID: configID, ApprovalDisposition: "dry"}
	p.Standing[0].KillSwitchEngaged = true
	p.Standing[0].EngagementID = &in.ID
	for _, basis := range []string{"cumulative", "daily", "gate"} {
		p.Book = append(p.Book, event.StateBook{
			Basis: basis, Positions: []event.StatePosition{}, InterveningCashlessSnapshotIDs: []string{},
			FillsThroughBasis: []event.StateFillReference{}, WindowFills: []event.StateFillReference{},
		})
	}
	return p
}

func recording(t *testing.T, strategy string) []journal.Entry {
	config, rules := "boost-dry-run.json", targetweight.BoostRulesVersion
	if strategy == "momentum" {
		config, rules = "momentum-d7f-dry-run.json", targetweight.MomentumRulesVersion
	}
	var cfg event.TargetWeightConfigurationPayload
	check(t, json.Unmarshal(read(t, filepath.Join("..", "engine", "testdata", config)), &cfg))
	cfg.AccountID = "synthetic-" + strategy
	cfg.DefaultCashBuffer()
	check(t, cfg.Validate())
	if cfg.Mode != "dry-run" || cfg.StrategyID != strategy {
		t.Fatal("expected the strategy's dry-run configuration")
	}
	hash := event.TargetWeightConfigurationHash(cfg)
	version := event.ComposeStrategyVersion(strategy, rules, "synthetic")
	envelope := func(seq uint64, id, typ, source string, schema uint32, payload any) event.Envelope {
		raw, err := json.Marshal(payload)
		check(t, err)
		at := time.Date(2026, 1, 5, 15, 0, int(seq), 0, time.UTC)
		return event.Envelope{
			ID: id, Type: typ, Source: source, Sequence: seq, EventTime: at, RecordedAt: at,
			EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: schema,
			StrategyVersion: version, ConfigurationHash: hash, Payload: raw, PayloadHash: event.HashPayload(raw),
		}
	}
	first := envelope(1, "configuration:"+hash, event.TargetWeightConfigurationEventType, "engine", cfg.SchemaVersion(), cfg)
	entries := []journal.Entry{{Kind: journal.KindInput, Envelope: first}}
	for _, seq := range []uint64{2, 3} {
		sw := event.KillSwitchPayload{
			AccountID: cfg.AccountID, AsOf: first.EventTime.Add(time.Duration(seq-1) * time.Second),
			Engaged: seq == 2, Operator: "fixture", Detail: "synthetic switch",
		}
		check(t, sw.Validate())
		in := envelope(seq, fmt.Sprintf("switch:%d", seq), event.KillSwitchEventType, "operator", event.KillSwitchSchemaVersion, sw)
		state := switchState(cfg, first.ID, in)
		out := envelope(seq, fmt.Sprintf("account-state:%d", seq), event.AccountStateEventType, "target-weight", 1, state)
		_, err := event.DecodeAccountState(out.Payload, out.SchemaVersion)
		check(t, err)
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: in},
			journal.Entry{Kind: journal.KindDecision, Envelope: replay.Stamp(in, out, seq-1)})
	}
	return entries
}

type logBuffer struct{ bytes.Buffer }

func (*logBuffer) Sync() error { return nil }

func control(t *testing.T, format string, entries []journal.Entry) []byte {
	first := entries[0].Envelope
	return controlWithIdentity(t, format, entries, first.ConfigurationHash, first.StrategyVersion)
}

func controlWithIdentity(t *testing.T, format string, entries []journal.Entry, hash, version string) []byte {
	var b logBuffer
	if format == "log" {
		log, err := journal.CreateLog(&b, journal.NewLogHeader(hash, version))
		check(t, err)
		start := 0
		for i := 1; i < len(entries); i++ {
			if entries[i].Kind == journal.KindInput {
				check(t, log.Append(entries[start:i]))
				start = i
			}
		}
		check(t, log.Append(entries[start:]))
	} else {
		first := entries[0].Envelope
		end := first.EventTime
		for _, entry := range entries {
			if entry.Kind == journal.KindInput && entry.Envelope.EventTime.After(end) {
				end = entry.Envelope.EventTime
			}
		}
		h := journal.NewHeader(hash, version, first.EventTime, end)
		check(t, journal.Write(&b, h, entries))
	}
	return b.Bytes()
}

func writeFixture(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}

func TestFixtureRefusesOccupiedPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boost.log")
	original := []byte("existing recording")
	check(t, writeFixture(path, original))
	if err := writeFixture(path, []byte("replacement")); !errors.Is(err, os.ErrExist) {
		t.Errorf("want occupied destination error, got %v", err)
	}
	if !bytes.Equal(read(t, path), original) {
		t.Fatal("exporter changed existing recording")
	}
}

func runFile(t *testing.T, name, format string, data []byte, want uint64) (path string, status int, stdout, stderr string) {
	t.Helper()
	dir := *fixtures
	if dir == "" {
		dir = t.TempDir()
	}
	path = filepath.Join(dir, name+"."+format)
	check(t, writeFixture(path, data))
	var out, diagnostic bytes.Buffer
	status = run([]string{format, path, strconv.FormatUint(want, 10)}, &out, &diagnostic)
	if !bytes.Equal(read(t, path), data) {
		t.Fatalf("helper changed %s", path)
	}
	return path, status, out.String(), diagnostic.String()
}

func TestSupportedState(t *testing.T) {
	for _, strategy := range []string{"boost", "momentum"} {
		entries := recording(t, strategy)
		for _, format := range []string{"log", "journal"} {
			t.Run(strategy+"/"+format, func(t *testing.T) {
				_, status, out, diagnostic := runFile(t, strategy, format, control(t, format, entries), 3)
				if status != 0 || diagnostic != "" || out != string(entries[4].Envelope.Payload)+"\n" {
					t.Fatalf("want input 3, got status %d, stdout %q, stderr %q", status, out, diagnostic)
				}
			})
		}
	}
}

// changedVersion repairs a copy from the affected record through the end.
// Even a zero schema needs a valid chain, though the writers reject it
// before hashing (ADR 0017, ADR 0027).
func changedVersion(t *testing.T, data []byte, format string, at int, version uint32) []byte {
	t.Helper()
	lines := bytes.Split(data, []byte("\n"))
	var header map[string]any
	check(t, json.Unmarshal(lines[0], &header))
	previous := sha256.Sum256(event.CanonicalBytes(header))
	var last uint64
	var hash string
	for i, line := range lines[1 : len(lines)-1] {
		var r journal.Record
		if format == "log" {
			var wrapper struct {
				Record *journal.Record `json:"record"`
			}
			check(t, json.Unmarshal(line, &wrapper))
			if wrapper.Record == nil {
				lines[i+1] = []byte(fmt.Sprintf(`{"commit":{"sequence":%d,"record_hash":%q}}`, last, hash))
				continue
			}
			r = *wrapper.Record
		} else {
			check(t, json.Unmarshal(line, &r))
		}
		if r.Sequence == uint64(at) {
			r.Envelope.SchemaVersion = version
			line = bytes.Replace(line, []byte(`"schema_version":1`), fmt.Appendf(nil, `"schema_version":%d`, version), 1)
		}
		hashed := append(previous[:], r.Kind...)
		previous = sha256.Sum256(append(hashed, event.CanonicalEnvelopeBytes(r.Envelope)...))
		last = r.Sequence
		hash = fmt.Sprintf("sha256:%x", previous)
		lines[i+1] = bytes.Replace(line, []byte(r.RecordHash), []byte(hash), 1)
	}
	return bytes.Join(lines, []byte("\n"))
}

func TestUnknownStateVersionRefused(t *testing.T) {
	testRefusal(t, 5, 2, math.MaxUint32)
}

func TestEarlierStateVersionRefused(t *testing.T) {
	testRefusal(t, 3, 2, math.MaxUint32)
}

func TestZeroStateVersionRefused(t *testing.T) {
	testRefusal(t, 3, 0)
	testRefusal(t, 5, 0)
}

func testRefusal(t *testing.T, at int, versions ...uint32) {
	t.Helper()
	for _, strategy := range []string{"boost", "momentum"} {
		entries := recording(t, strategy)
		for _, format := range []string{"log", "journal"} {
			data := control(t, format, entries)
			for _, version := range versions {
				name := fmt.Sprintf("%s-record-%d-v%d", strategy, at, version)
				t.Run(name+"/"+format, func(t *testing.T) {
					changed := changedVersion(t, data, format, at, version)
					want := fmt.Sprintf("record %d: unsupported account state schema version %d", at, version)
					if version == 0 {
						want = fmt.Sprintf("record %d: invalid event envelope: schema version must be positive", at)
					}
					checkRefusal(t, name, format, changed, 3, want)
				})
			}
		}
	}
}

func TestEarlierInput(t *testing.T) {
	for _, strategy := range []string{"boost", "momentum"} {
		entries := recording(t, strategy)
		for _, format := range []string{"log", "journal"} {
			for _, version := range []uint32{1, 2} {
				name := fmt.Sprintf("%s-earlier-v%d", strategy, version)
				t.Run(name+"/"+format, func(t *testing.T) {
					data := control(t, format, entries)
					if version == 2 {
						data = changedVersion(t, data, format, 5, version)
					}
					_, status, out, diagnostic := runFile(t, name, format, data, 2)
					if status != 0 || diagnostic != "" || out != string(entries[2].Envelope.Payload)+"\n" {
						t.Fatalf("want engaged input 2, got status %d, %d stdout bytes, stderr %s", status, len(out), diagnostic)
					}
				})
			}
		}
	}
}

func checkRefusal(t *testing.T, name, format string, data []byte, input uint64, want string) {
	t.Helper()
	path, status, out, diagnostic := runFile(t, name, format, data, input)
	if status == 0 || out != "" {
		t.Fatalf("want %q without output, got status %d and %d stdout bytes", want, status, len(out))
	}
	var refusal struct{ File, Error string }
	if err := json.Unmarshal([]byte(diagnostic), &refusal); err != nil {
		t.Fatalf("want structured refusal, got %q", diagnostic)
	}
	if refusal.File != path || !strings.Contains(refusal.Error, want) {
		t.Fatalf("want %s and %q, got %s", path, want, diagnostic)
	}
}

// Insert a decision after the state with the chain and output sequence
// intact, so only the state's position or count is wrong (ADR 0030 §§1, 4).
func afterState(t *testing.T, strategy string, at int, duplicate bool) []journal.Entry {
	entries := recording(t, strategy)
	extra := entries[at-1]
	e := &extra.Envelope
	e.Sequence++
	if !duplicate {
		e.ID += ":extra"
		halt := event.EngineStatePayload{
			State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "synthetic limit",
		}
		e.Type, e.SchemaVersion = event.EngineStateEventType, halt.RecordVersion()
		check(t, halt.ValidateSchema(e.SchemaVersion))
		payload, err := json.Marshal(halt)
		check(t, err)
		e.Payload, e.PayloadHash = payload, event.HashPayload(payload)
	}
	for i := at; i < len(entries); i++ {
		if entries[i].Kind == journal.KindDecision {
			entries[i].Envelope.Sequence++
		}
	}
	return slices.Insert(entries, at, extra)
}

func ordinaryBeforeState(t *testing.T, strategy string) []journal.Entry {
	entries := afterState(t, strategy, 3, false)
	entries[2], entries[3] = entries[3], entries[2]
	entries[2].Envelope.Sequence, entries[3].Envelope.Sequence = 1, 2
	return entries
}

func TestOrdinaryDecisionBeforeState(t *testing.T) {
	for _, strategy := range []string{"boost", "momentum"} {
		entries := ordinaryBeforeState(t, strategy)
		for _, format := range []string{"log", "journal"} {
			t.Run(strategy+"/"+format, func(t *testing.T) {
				name := strategy + "-ordinary-before-state"
				_, status, out, diagnostic := runFile(t, name, format, control(t, format, entries), 2)
				if status != 0 || diagnostic != "" || out != string(entries[3].Envelope.Payload)+"\n" {
					t.Fatalf("want input 2 after ordinary decision, got status %d, %d stdout bytes, stderr %s", status, len(out), diagnostic)
				}
			})
		}
	}
}

func TestDecisionBeforeFirstInputRefused(t *testing.T) {
	for _, strategy := range []string{"boost", "momentum"} {
		for _, kind := range []string{"state", "ordinary"} {
			entries := recording(t, strategy)
			if kind == "ordinary" {
				entries = ordinaryBeforeState(t, strategy)
			}
			first := entries[0].Envelope
			last := entries[len(entries)-2].Envelope
			header := journal.NewHeader(first.ConfigurationHash, first.StrategyVersion, first.EventTime, last.EventTime)
			entries[0], entries[1], entries[2] = entries[2], entries[0], entries[1]
			var b bytes.Buffer
			check(t, journal.Write(&b, header, entries))

			// The log writer requires an input first. Restore the decision
			// kind and repair the chain and commits without changing any
			// version (record numbers start at 1, ADR 0027).
			entries[0].Kind = journal.KindInput
			log := control(t, "log", entries)
			log = bytes.Replace(log, []byte(`"kind":"input"`), []byte(`"kind":"decision"`), 1)
			log = changedVersion(t, log, "log", 0, 0)
			for _, input := range []uint64{0, 3} {
				name := fmt.Sprintf("%s-leading-%s-%d", strategy, kind, input)
				t.Run(name+"/journal", func(t *testing.T) {
					checkRefusal(t, name, "journal", b.Bytes(), input, "record 1: decision before the first input")
				})
				t.Run(name+"/log", func(t *testing.T) {
					checkRefusal(t, name, "log", log, input, `record 1 is "decision" where the group needs "input"`)
				})
			}
		}
	}
}

func TestStateMustEndGroup(t *testing.T) {
	for _, strategy := range []string{"boost", "momentum"} {
		for _, at := range []int{3, 5} {
			for _, tc := range []struct{ name, reason string }{
				{"duplicate", "duplicate account state"},
				{"nonlast", "account state must be last in its group"},
			} {
				entries := afterState(t, strategy, at, tc.name == "duplicate")
				name := fmt.Sprintf("%s-%s-after-%d", strategy, tc.name, at)
				if sameID := entries[at].Envelope.ID == entries[at-1].Envelope.ID; sameID != (tc.name == "duplicate") {
					t.Errorf("%s: unexpected decision IDs %q and %q", name, entries[at-1].Envelope.ID, entries[at].Envelope.ID)
				}
				for _, format := range []string{"log", "journal"} {
					t.Run(name+"/"+format, func(t *testing.T) {
						data := control(t, format, entries)
						checkRefusal(t, name, format, data, 3, fmt.Sprintf("record %d: %s", at+1, tc.reason))
						if at == 5 {
							_, status, out, diagnostic := runFile(t, name+"-earlier", format, data, 2)
							if status != 0 || diagnostic != "" || out != string(entries[2].Envelope.Payload)+"\n" {
								t.Fatalf("want input 2 despite later %s, got status %d, stderr %s", tc.name, status, diagnostic)
							}
						}
					})
				}
			}
		}
	}
}

func TestStateFiledAsInputRefused(t *testing.T) {
	for _, format := range []string{"log", "journal"} {
		t.Run(format, func(t *testing.T) {
			entries := recording(t, "boost")
			entries[2].Kind = journal.KindInput
			entries[2].Envelope.SchemaVersion = 2
			checkRefusal(t, "state-as-input", format, control(t, format, entries), 3,
				"record 3: account state must be a decision")
		})
	}
}

func TestInputSequenceRefused(t *testing.T) {
	for _, format := range []string{"log", "journal"} {
		for _, tc := range []struct {
			name string
			last uint64
		}{
			{"duplicate", 3},
			{"decreasing", 2},
		} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				entries := recording(t, "boost")
				entries[1].Envelope.Sequence = 3
				entries[3].Envelope.Sequence = tc.last
				entries[4].Envelope.SchemaVersion = 2
				checkRefusal(t, tc.name, format, control(t, format, entries), 3,
					fmt.Sprintf("record 4: input sequence %d must be greater than 3", tc.last))
			})
		}
		t.Run("late-duplicate/"+format, func(t *testing.T) {
			entries := recording(t, "boost")
			repeat := entries[1]
			repeat.Envelope.ID = "switch:repeat"
			entries = append(entries, repeat)
			checkRefusal(t, "late-duplicate", format, control(t, format, entries), 2,
				"record 6: input sequence 2 must be greater than 3")
		})
	}
}
