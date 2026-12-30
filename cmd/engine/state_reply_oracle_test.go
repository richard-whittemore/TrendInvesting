package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"reflect"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

type replyPlan struct {
	clearance operator.Record
	withheld  bool
	startFixture
	comp     composition
	inputs   []event.Envelope
	requests []replyRequest
	original []replyResult
}

type replyRequest struct {
	sent           event.Envelope
	at             uint64
	target, repeat bool
	raw, frame     []byte
	wire           []event.Envelope
}

type replyResult struct {
	input  event.Envelope
	out    []event.Envelope
	reason string
}

func captureReply(in event.Envelope, out []event.Envelope, err error) replyResult {
	in.Payload = bytes.Clone(in.Payload)
	r := replyResult{input: in, out: cloneConclusion(out)}
	if err != nil {
		r.reason = err.Error()
	}
	return r
}

// freeze takes the original ordered emissions before any recorder,
// writer or decider runs (ADR 0030 §1). An unbundled emission still
// spends one decision number, even on refusal.
func (p *replyPlan) freeze(t *testing.T) {
	h := p.comp.handler
	if p.opts.approvalPath != "" {
		startCheck(t, armApproval(h, &p.approval))
	}
	seen := map[string]bool{}
	var seq uint64
	var wire [][]event.Envelope
	for i, in := range p.inputs {
		startCheck(t, in.Validate())
		if seen[in.ID] || in.Sequence != uint64(i+1) {
			t.Fatalf("unexpected input %s at %d", in.ID, i+1)
		}
		seen[in.ID] = true
		in.Payload = bytes.Clone(in.Payload)
		out, err := h.Apply(t.Context(), in)
		r := captureReply(in, out, err)
		p.checkOutcome(t, r)
		p.original = append(p.original, r)
		wire = append(wire, stampOriginal(t, in, r.out, &seq))
	}
	for i := range p.requests {
		q := &p.requests[i]
		r := p.original[q.at-1]
		if r.reason == "" {
			q.wire = wire[q.at-1]
		}
		q.frame = expectedFrame(t, r.input, q.sent.Sequence, q.wire, r.reason)
	}
}

func stampOriginal(t *testing.T, in event.Envelope, out []event.Envelope, seq *uint64) []event.Envelope {
	stamped := cloneConclusion(out)
	for i := range stamped {
		d := &stamped[i]
		*seq++
		d.Sequence, d.CausationID, d.CorrelationID = *seq, in.ID, in.CorrelationID
		if d.CorrelationID == "" {
			d.CorrelationID = in.ID
		}
		startCheck(t, d.Validate())
	}
	return stamped
}

// expectedFrame encodes the entire adapter response, including the LF
// and the distinction between absent and inherited correlation (ADR 0027 §4).
func expectedFrame(t *testing.T, in event.Envelope, sent uint64, wire []event.Envelope, reason string) []byte {
	var response transport.Response
	if reason != "" {
		e := &transport.ProtocolError{Code: "decider_failed", CausationID: in.ID, Message: reason}
		if in.Sequence != sent {
			e.Sequence = in.Sequence
			e.Message += fmt.Sprintf(" (operator inputs were recorded first, so %s was applied at sequence %d)", in.ID, in.Sequence)
		}
		response.Error = e
	} else {
		payload := startJSON(t, struct {
			Decisions []event.Envelope `json:"decisions"`
		}{append([]event.Envelope{}, wire...)})
		response.Envelope = &event.Envelope{
			ID: "decisions:" + in.ID, Type: "engine.decisions", SchemaVersion: 1, EnvelopeVersion: 1,
			EventTime: in.EventTime, RecordedAt: in.RecordedAt, Sequence: in.Sequence,
			CorrelationID: in.CorrelationID, CausationID: in.ID, Source: "engine", StrategyVersion: in.StrategyVersion,
			ConfigurationHash: in.ConfigurationHash, PayloadHash: fmt.Sprintf("%x", sha256.Sum256(payload)), Payload: payload,
		}
		startCheck(t, response.Envelope.Validate())
	}
	return append(startJSON(t, response), '\n')
}

func (p *replyPlan) entries(t *testing.T, enabled bool) []journal.Entry {
	var entries []journal.Entry
	var seq uint64
	for _, r := range p.original {
		in := r.input
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: in})
		out := cloneConclusion(r.out)
		if enabled && in.Sequence > 1 {
			s := p.stub(in)
			if in.Sequence == 2 {
				s.Start = &event.StateStart{ConfigurationInputID: p.inputs[0].ID, ApprovalDisposition: "dry"}
				if p.opts.approvalPath != "" {
					s.Start.ApprovalDisposition = "accepted"
					s.Start.AcceptedApprovalID = new(in.ID)
					s.Standing[0].AcceptedApprovalID = new(in.ID)
				}
			}
			out = append(out, conclusionEnvelope(t, in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, 1, s))
		}
		for _, d := range stampOriginal(t, in, out, &seq) {
			entries = append(entries, journal.Entry{Kind: journal.KindDecision, Envelope: d})
		}
	}
	return entries
}

func (p *replyPlan) checkEvidence(t *testing.T, got, want []journal.Entry, enabled bool) {
	compareStartEntries(t, got, want)
	marks := journal.Refusals(got)
	var prior string
	var n int
	for i := 0; i < len(got); {
		in := got[i].Envelope
		r := p.original[in.Sequence-1]
		checkRecordedInput(t, in)
		if in.Type == event.OrderLifecycleEventType || in.Type == event.RebalanceClearedEventType {
			n++
			mark := got[i+1].Envelope
			reason, err := event.RefusalMarkReason(in, mark)
			startCheck(t, err)
			m, ok := marks[i]
			if !ok || m.Damaged != nil || m.Reason != r.reason || reason != r.reason || mark.SchemaVersion != 1 || mark.ID != "input-refused:"+in.ID {
				t.Fatalf("wrong mark at entry %d: %+v", i, m)
			}
		}
		i += 1 + len(r.out)
		if !enabled || in.Sequence == 1 {
			continue
		}
		d := got[i].Envelope
		i++
		s, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		if s.AccountID != p.cfg.AccountID || s.StrategyID != p.cfg.StrategyID || s.InputID != in.ID || s.InputType != in.Type || s.InputSequence != in.Sequence ||
			d.ID != fmt.Sprintf("account-state:%d", in.Sequence) || d.Source != "target-weight" || d.SchemaVersion != 1 || d.EventTime != in.EventTime || d.RecordedAt != in.RecordedAt {
			t.Fatalf("bad state binding at %d", in.Sequence)
		}
		if prior == "" {
			if s.PreviousStateID != nil || s.Start == nil || s.Start.ConfigurationInputID != p.inputs[0].ID || len(s.Standing) != 1 || s.Standing[0].State != "normal" || !emptyStartBooks(s.Book) {
				t.Fatal("incomplete opening state")
			}
			if p.cfg.StrategyID == "momentum" {
				if s.Start.ApprovalDisposition != "accepted" || !reflect.DeepEqual(s.Start.AcceptedApprovalID, &in.ID) || !reflect.DeepEqual(s.Standing[0].AcceptedApprovalID, &in.ID) ||
					len(s.CashAccount) != 1 || s.CashAccount[0].CashRule != p.cfg.Execution.CashRule {
					t.Fatal("missing approved Momentum opening")
				}
			} else if s.Start.ApprovalDisposition != "dry" || s.Start.AcceptedApprovalID != nil {
				t.Fatal("expected dry start")
			}
		} else if s.Start != nil || s.PreviousStateID == nil || *s.PreviousStateID != prior {
			t.Fatalf("wrong predecessor for %s", d.ID)
		}
		prior = d.ID
		if in.Type == event.OrderLifecycleEventType || in.Type == event.RebalanceClearedEventType {
			report := s.Report
			if report == nil || report.Outcome != "refused" || report.RefusalDecisionID == nil || *report.RefusalDecisionID != got[i-2].Envelope.ID ||
				report.OriginalInputID != nil || report.ExecutionID != nil || len(s.Fills) != 0 || len(s.Orders) != 0 {
				t.Fatalf("bad refused report: %+v", report)
			}
		} else if s.Report != nil {
			t.Fatalf("unexpected report for %s", in.ID)
		}
	}
	if len(marks) != n {
		t.Fatalf("got %d marks, want %d", len(marks), n)
	}
}

func frameMismatch(want, got []byte) error {
	if bytes.Equal(want, got) {
		return nil
	}
	i := 0
	for i < min(len(want), len(got)) && want[i] == got[i] {
		i++
	}
	return fmt.Errorf("frame differs at byte %d: want %.80q, got %.80q", i, want[i:], got[i:])
}

func (p *replyPlan) compare(t *testing.T, off, on [][]byte, projection bool) {
	if len(on) != len(p.requests) || len(off) != len(p.requests) {
		t.Fatal("wrong number of responses")
	}
	var setupFailures int
	for i, q := range p.requests {
		want := q.frame
		if projection && p.original[q.at-1].reason != "" {
			want = []byte(p.original[q.at-1].reason)
		}
		for _, twin := range []struct {
			name string
			raw  []byte
		}{{"off", off[i]}, {"on", on[i]}} {
			if err := frameMismatch(want, twin.raw); err != nil {
				if !q.target && i != 0 {
					setupFailures++
					continue
				}
				t.Errorf("%s writer %s: %v (account state present: %t)", q.sent.ID, twin.name, err, bytes.Contains(twin.raw, []byte(event.AccountStateEventType)))
			}
		}
		if !bytes.Equal(off[i], on[i]) && (q.target || setupFailures == 0) {
			t.Errorf("twins differ at %s", q.sent.ID)
		}
	}
	if setupFailures != 0 {
		t.Errorf("%d setup frame mismatches", setupFailures)
	}
}

// controls damages only test-owned responses, leaving all commits and
// earlier exchanges intact (ADR 0030 §7 decision 2).
func (p *replyPlan) controls(t *testing.T) {
	reject := func(name string, q replyRequest, bad []byte) {
		t.Helper()
		if err := frameMismatch(q.frame, bad); err == nil {
			t.Fatalf("accepted %s", name)
		} else {
			t.Logf("rejected %s: %v", name, err)
		}
	}
	last := p.requests[len(p.requests)-1]
	r := p.original[last.at-1]
	if r.input.Type == event.ReconciliationEventType {
		bad := expectedFrame(t, r.input, last.sent.Sequence, last.wire[:1], "")
		reject("both missing engine state (off)", last, bad)
		reject("both missing engine state (on)", last, bytes.Clone(bad))
	}
	if len(last.wire) > 0 && r.reason == "" {
		stored := cloneConclusion(last.wire)
		for i := range stored {
			stored[i].Sequence += last.at - 2
		}
		reject(fmt.Sprintf("hide only state, decision %d instead of %d", stored[0].Sequence, last.wire[0].Sequence), last,
			expectedFrame(t, r.input, last.sent.Sequence, stored, ""))
	}
	if r.input.Type == event.OrderLifecycleEventType {
		e := transport.ProtocolError{Code: "decider_failed", CausationID: r.input.ID, Message: r.reason}
		progress := fmt.Sprintf(" (operator inputs were recorded first, so %s was applied at sequence %d)", r.input.ID, last.at)
		if last.at == last.sent.Sequence {
			e.Sequence = last.at
		} else {
			e.Message += progress
		}
		altered := func() []byte { return append(startJSON(t, transport.Response{Error: &e}), '\n') }
		reject("wrong progress sequence", last, altered())
		if last.at == last.sent.Sequence {
			e.Sequence = 0
			e.Message += progress
		} else {
			e.Sequence = last.at
			e.Message = r.reason
		}
		reject("wrong progress suffix", last, altered())
	}
	if p.withheld {
		for _, q := range p.requests[1:3] {
			reject("unmarked refusal became success", q, expectedFrame(t, p.inputs[2], 3, nil, ""))
		}
		wrong := cloneConclusion(last.wire)
		wrong[0].Sequence = 2
		reject("omitting only state 3, wire 2 instead of 1", last, expectedFrame(t, r.input, 5, wrong, ""))
	}
}

func (p *replyPlan) checkNumbers(t *testing.T, sent, applied, wire, stored uint64) {
	t.Helper()
	last := p.requests[len(p.requests)-1]
	if last.sent.Sequence != sent || last.at != applied || len(p.inputs) != int(applied) {
		t.Fatalf("last request sent at %d, applied at %d", last.sent.Sequence, last.at)
	}
	if wire == 0 {
		if len(last.wire) != 0 {
			t.Fatal("unexpected decision in final reply")
		}
		return
	}
	if len(last.wire) == 0 || last.wire[0].Sequence != wire {
		t.Fatalf("expected wire decision %d", wire)
	}
	entries := p.entries(t, true)
	first := entries[len(entries)-1-len(last.wire)].Envelope
	if first.Sequence != stored || first.ID != last.wire[0].ID {
		t.Fatalf("expected stored decision %d", stored)
	}
}

// Check payloads against the recorded version, including the synthetic
// month's older account and mark versions (ADR 0015).
func checkRecordedInput(t *testing.T, in event.Envelope) {
	t.Helper()
	var single interface{ Validate() error }
	var version uint32
	switch in.Type {
	case event.TargetWeightConfigurationEventType:
		decodeReplyPayload(t, in, &event.TargetWeightConfigurationPayload{})
	case event.OperatorRunApprovedEventType:
		_, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
		startCheck(t, err)
	case event.RebalanceClearedEventType:
		single, version = &event.RebalanceClearedPayload{}, event.RebalanceClearedSchemaVersion
	case event.CashMovementEventType:
		decodeReplyPayload(t, in, &event.CashMovementPayload{})
	case event.CompletedBarEventType:
		single, version = &event.CompletedBarAdjustedPayload{}, event.CompletedBarAdjustedVersion
	case event.MarkRecordedEventType:
		decodeReplyPayload(t, in, &event.MarkRecordedPayload{})
	case event.SessionClosedEventType:
		single, version = &event.SessionClosedPayload{}, event.SessionClosedSchemaVersion
	case event.SessionCalendarEventType:
		single, version = &event.SessionCalendarPayload{}, event.SessionCalendarSchemaVersion
	case event.UniverseSnapshotEventType:
		single, version = &event.UniverseSnapshotPayload{}, event.UniverseSnapshotSchemaVersion
	case event.AccountSnapshotEventType:
		if in.SchemaVersion == event.AccountSnapshotPositionsVersion {
			decodeReplyPayload(t, in, &event.AccountPositionsSnapshotPayload{})
		} else {
			decodeReplyPayload(t, in, &event.AccountCashSnapshotPayload{})
		}
	case event.ReconciliationEventType:
		decodeReplyPayload(t, in, &event.ReconciliationPayload{})
	case event.OrderLifecycleEventType:
		decodeReplyPayload(t, in, &event.LimitOrderLifecyclePayload{})
	default:
		t.Fatalf("unexpected recorded type %s", in.Type)
	}
	if single != nil {
		if in.SchemaVersion != version {
			t.Fatalf("unexpected version %d for %s", in.SchemaVersion, in.ID)
		}
		startCheck(t, event.DecodeStrict(in.Payload, single))
		startCheck(t, single.Validate())
	}
}
