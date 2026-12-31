package targetweight

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func checkAcceptedRecord(t *testing.T, h *Handler, in event.Envelope) {
	t.Helper()
	got, ok := h.momentum.acceptedApproval()
	if !ok || got.id != in.ID || got.schemaVersion != in.SchemaVersion || got.payloadHash != event.HashPayload(in.Payload) {
		t.Fatalf("accepted approval = %+v, present = %t, want %q version %d hash %s", got, ok, in.ID, in.SchemaVersion, event.HashPayload(in.Payload))
	}
}

// The handler accepts facts even when the opening builder cannot yet
// state their earlier group (ADR 0030 §§1–2).
func TestMomentumAcceptedRecord(t *testing.T) {
	for _, kind := range []string{"first", "unarmed", "version_6", "version_7", "prior_book", "carried", "halted", "degraded", "carried_incident"} {
		t.Run(kind, func(t *testing.T) {
			h, _ := momentumOpening(t, momentumOpeningConfig(), kind != "unarmed")
			a := openingIRAApproval()
			switch kind {
			case "prior_book":
				a = priorIRAApproval()
				a.StartingBook = nil
			case "carried", "carried_incident":
				a = carriedIRAApproval()
				if kind == "carried_incident" {
					a.IncidentInForce = openingIncident(true)
				}
			case "halted", "degraded":
				a = priorIRAApproval()
				a.IncidentInForce = openingIncident(kind == "degraded")
			}
			in := momentumApprovalInput(t, h, a)
			switch kind {
			case "version_6":
				in.SchemaVersion = 6
			case "version_7":
				in.SchemaVersion = 7
			case "first":
				// Leave the envelope's hash stale. Even insignificant whitespace
				// belongs to the bytes the handler read (event.HashPayload).
				in.Payload = append(in.Payload, ' ')
			}
			out, err := h.Apply(t.Context(), in)
			if err != nil || !h.approved || len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType {
				t.Fatalf("approval not accepted: %d decisions, %v", len(out), err)
			}
			checkAcceptedRecord(t, h, in)
		})
	}
}

// A refusal cannot create or replace the facts of an acceptance (ADR 0030 §1).
func TestMomentumRefusedRecord(t *testing.T) {
	for _, kind := range []string{"configuration", "account", "boost_shaped", "carried_incident", "calendar"} {
		t.Run(kind, func(t *testing.T) {
			h, _ := momentumOpening(t, momentumOpeningConfig(), true)
			a := openingIRAApproval()
			switch kind {
			case "account":
				a.AccountID = "DUOTHER"
			case "boost_shaped":
				a.Momentum, a.Boost.Latched = nil, new(false)
			case "carried_incident":
				a = carriedIRAApproval()
				a.IncidentInForce = openingIncident(true)
			}
			in := momentumApprovalInput(t, h, a)
			switch kind {
			case "configuration", "carried_incident":
				in.ConfigurationHash = event.HashPayload([]byte("other"))
			case "calendar":
				in = openingCalendar(t, h)
			}
			out, err := h.Apply(t.Context(), in)
			if err == nil || h.approved || len(out) != 0 {
				t.Fatalf("want refusal without acceptance, got %d decisions, %v", len(out), err)
			}
			if got, ok := h.momentum.acceptedApproval(); ok || got != (acceptedApproval{}) {
				t.Fatalf("refused input left approval %+v", got)
			}
		})
	}
	t.Run("second", func(t *testing.T) {
		h, first := acceptedBase(t, openingIRAApproval())
		checkAcceptedRecord(t, h, first.Input)
		second := momentumApprovalInput(t, h, carriedIRAApproval())
		second.ID, second.Sequence = "second", 3
		out, err := h.Apply(t.Context(), second)
		if err == nil || !strings.Contains(err.Error(), "an approval comes once") || len(out) != 0 || !h.approved {
			t.Fatalf("second approval: %d decisions, %v", len(out), err)
		}
		checkAcceptedRecord(t, h, first.Input)
	})
}

// An acceptance that cannot be stamped leaves the handler approved but
// gives the writer no usable start (ADR 0030 §§1–3).
func TestMomentumAcceptedRecordStampFailure(t *testing.T) {
	h, w := momentumOpening(t, momentumOpeningConfig(), true)
	var result StateResult
	build := w.build
	w.build = func(r StateResult) (event.AccountStatePayload, error) {
		result = r
		return build(r)
	}

	in := momentumApprovalInput(t, h, openingIRAApproval())
	in.ID = "" // RunApprovalAcceptedPayload.Validate requires the approval ID.
	out, err := w.Apply(t.Context(), in)
	if !h.approved || len(out) != 0 || len(result.Decisions) != 0 || result.ApprovalDisposition != "required-approval-not-accepted" {
		t.Fatalf("approved = %t, writer decisions = %d, builder decisions = %d, disposition = %q, error = %v",
			h.approved, len(out), len(result.Decisions), result.ApprovalDisposition, err)
	}
	if result.Err == nil || !strings.Contains(result.Err.Error(), "approval id is required") ||
		!errors.Is(err, result.Err) || !errors.Is(err, errUnsupportedOpening) {
		t.Fatalf("want acceptance validation error (%v) and unsupported opening, got %v", result.Err, err)
	}
	checkAcceptedRecord(t, h, in)

	later := openingCalendar(t, h)
	later.Sequence = 3
	out, err = w.Apply(t.Context(), later)
	if h.prelude || len(out) != 0 || err == nil || !strings.Contains(err.Error(), "no usable starting state") {
		t.Fatalf("calendar after failed acceptance: prelude = %t, %d decisions, %v", h.prelude, len(out), err)
	}
}

// Use the plain durable recorder so each log includes the acceptance.
// The test-only account-state builder still stops before commit (ADR 0030 §§1–2).
func TestMomentumAcceptedRecordPerRun(t *testing.T) {
	total := momentumOpeningConfig()
	total.Execution.CashRule = event.CashRuleTotal
	cash := momentumOpeningConfig()
	cash.AccountID = "DUOTHER"
	cash.Execution.AccountType, cash.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount

	type run struct {
		h        *Handler
		rec      *journal.Recorder
		log      durableLog
		approval event.Envelope
	}
	start := func(cfg event.TargetWeightConfigurationPayload) *run {
		t.Helper()
		h, err := New("momentum/"+MomentumRulesVersion+"+fixture", cfg, Options{DecideFrom: refusalAt})
		if err != nil {
			t.Fatal(err)
		}
		h.AwaitApproval()
		r := &run{h: h}
		log, err := journal.CreateLog(&r.log, journal.NewLogHeader(h.hash, h.strategyVersion))
		if err != nil {
			t.Fatal(err)
		}
		r.rec = journal.NewDurableRecorder(h, log, journal.DefaultMaxRecords)
		in := reportOf(t, h, "config", event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), cfg)
		in.Source = "engine"
		if out, err := r.rec.Apply(t.Context(), in); err != nil || len(out) != 0 {
			t.Fatalf("configuration: %d decisions, %v", len(out), err)
		}
		a := openingIRAApproval()
		a.AccountID = cfg.AccountID
		r.approval = momentumApprovalInput(t, h, a)
		r.approval.ID = "approval:" + cfg.AccountID
		return r
	}
	accept := func(r *run) {
		t.Helper()
		out, err := r.rec.Apply(t.Context(), r.approval)
		if err != nil || !r.h.approved || len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType {
			t.Fatalf("%s: %d decisions, %v", r.approval.ID, len(out), err)
		}
	}

	first, second := start(total), start(cash)
	accept(first)
	accept(second)
	checkAcceptedRecord(t, first.h, first.approval)
	checkAcceptedRecord(t, second.h, second.approval)

	compare := func(r *run, cfg event.TargetWeightConfigurationPayload) {
		t.Helper()
		isolated := start(cfg)
		accept(isolated)
		if !bytes.Equal(r.log.Bytes(), isolated.log.Bytes()) {
			t.Errorf("%s: interleaved log differs from isolated log", r.approval.ID)
		}
	}
	compare(first, total)
	compare(second, cash)

	// Resume replays the recorded approval through a fresh handler, which
	// hashes the recorded bytes again; nothing is read back from memory
	// (ADR 0030 §4).
	resume := func(r *run, cfg event.TargetWeightConfigurationPayload) {
		t.Helper()
		recovery, err := journal.RecoverLog(bytes.NewReader(r.log.Bytes()))
		if err != nil || recovery.Torn != nil {
			t.Fatalf("%s: recover: %v", r.approval.ID, err)
		}
		h, err := New("momentum/"+MomentumRulesVersion+"+fixture", cfg, Options{DecideFrom: refusalAt})
		if err != nil {
			t.Fatal(err)
		}
		h.AwaitApproval()
		var out durableLog
		log, err := journal.CreateLog(&out, recovery.Header)
		if err != nil {
			t.Fatal(err)
		}
		rec := journal.NewDurableRecorder(h, log, journal.DefaultMaxRecords)
		if err := journal.Resume(t.Context(), rec, rec, recovery); err != nil {
			t.Fatalf("%s: resume: %v", r.approval.ID, err)
		}
		checkAcceptedRecord(t, h, r.approval)
		if !bytes.Equal(out.Bytes(), r.log.Bytes()) {
			t.Errorf("%s: resumed log differs from the recorded log", r.approval.ID)
		}
	}
	resume(first, total)
	resume(second, cash)
}
