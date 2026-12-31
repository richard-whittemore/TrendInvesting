package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// After a crash the engine must reproduce the committed release on request
// without spending another input or decision number (ADR 0027 §4, ADR 0030 §§1, 4).
func TestAccountStateResumeRedeliversCommittedRelease(t *testing.T) {
	p := &replyPlan{startFixture: firstFixture(t, "boost", "config")}
	p.comp = p.compose(t)
	p.inputs = []event.Envelope{p.comp.configEnvelope}
	boostRelease(t, p)
	p.freeze(t)
	p.checkNumbers(t, 6, 6, 2, 6)

	first := p.isolated(t)
	source := &replyProbe{plan: p, enabled: true}
	frames := source.direct(t, first, false)
	source.check(t, first, false)
	release := p.requests[len(p.requests)-1]
	original := frames[len(frames)-1]
	startCheck(t, frameMismatch(release.frame, original))

	resume := nextRun(t, filepath.Dir(first.logPath), "3")
	resume.resumePath = first.logPath
	crashed := readFile(t, resume.resumePath)
	// Only the release and the new observation go over the resumed socket.
	// The independent handler advances once, for the observation alone.
	p.requests = []replyRequest{release}
	at := boostSession(1).Add(-time.Hour)
	p.send(t, "first", event.ReconciliationEventType, event.ReconciliationSchemaVersion, at, event.ReconciliationPayload{
		AccountID: p.cfg.AccountID, ReconciliationID: "first", Trigger: event.ReconciliationTriggerMorning, AsOf: at,
		Unreadable: []string{event.ReconciliationComponentPositions}, Positions: []event.AccountPosition{}, Currency: "USD",
	}, true)
	p.predictNextReply(t, release.at+1)
	p.checkNumbers(t, 7, 7, 6, 11)

	resumed := &replyProbe{plan: p, enabled: true}
	got := resumed.serve(t, resume)
	startCheck(t, frameMismatch(original, got[0]))
	startCheck(t, frameMismatch(p.requests[1].frame, got[1]))
	// Compare every Apply and every Write/Sync pair after the engine joins.
	// The repeat must add none to the replayed prefix and one fresh group.
	resumed.check(t, resume, true)
	if !bytes.Equal(crashed, readFile(t, resume.resumePath)) || !bytes.HasPrefix(readFile(t, resume.logPath), crashed) {
		t.Fatal("resume changed the source or failed to reproduce its committed prefix")
	}
}

// TestStateRedelivery checks explicit requests on an open run (ADR 0027
// §4 and ADR 0030 §1). Each checkpoint owns a fresh pair of recordings so
// the same pending work can witness an accidental delivery at either one.
func TestStateRedelivery(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		setup                       func(*testing.T, *replyPlan)
		sent, applied, wire, stored uint64
	}{
		{"order/operator_flex", shiftedRelease, 5, 7, 2, 7},
		{"order/boost_dry", boostRelease, 6, 6, 2, 6},
		{"order/momentum_paper", momentumRelease, 401, 401, 3, 402},
		{"order/momentum_calendar", dualClose, 401, 401, 3, 402},
		{"engine_state", haltReply, 3, 3, 1, 2},
		{"refused/operator_flex", shiftedRefusal, 3, 5, 0, 0},
		{"refused/lifecycle", unshiftedRefusal, 3, 3, 0, 0},
		{"refused/second_bar", secondBar, 5, 5, 1, 4},
		{"quiet_mark", quietReplies, 3, 3, 0, 0},
	} {
		for _, when := range []string{"after_newer", "immediate"} {
			t.Run(tc.name+"/"+when, func(t *testing.T) {
				strategy, variant := "boost", "config"
				if tc.name == "order/momentum_paper" || tc.name == "order/momentum_calendar" {
					strategy, variant = "momentum", "empty"
				}
				p := &redeliveryPlan{replyPlan: &replyPlan{startFixture: firstFixture(t, strategy, variant)}}
				p.comp = p.compose(t)
				p.inputs = []event.Envelope{p.comp.configEnvelope}
				p.dual = tc.name == "order/momentum_calendar"
				tc.setup(t, p.replyPlan)
				p.freeze(t)
				p.checkNumbers(t, tc.sent, tc.applied, tc.wire, tc.stored)
				p.target = p.requests[len(p.requests)-1]
				if p.withheld {
					// The shared second-bar plan already schedules a repeat.
					// Drive it with the probes at the selected checkpoint instead.
					if !p.requests[2].repeat || p.requests[1].sent.ID != "bar:second" {
						t.Fatal("missing second bar and repeat")
					}
					p.target = p.requests[1]
					p.requests = append(p.requests[:2], p.requests[3:]...)
				} else if when == "after_newer" {
					p.extend(t, "newer", false)
				}
				p.continueAt(t, when)
				p.exerciseRedelivery(t)
			})
		}
	}
	for _, strategy := range []string{"boost", "momentum"} {
		for _, when := range []string{"after_newer", "immediate"} {
			for _, fill := range []struct {
				name, id string
				sell     bool
			}{
				{"accepted", "fill:part", false},
				{"refused", "fill:unknown", false},
				{"buy_rest", "fill:rest", false},
				{"sell_rest", "fill:rest", true},
			} {
				t.Run(fill.name+"/fill_"+strategy+"/"+when, func(t *testing.T) {
					p := redeliveryFills(t, strategy, fill.id, fill.sell)
					if when == "after_newer" && fill.id == "fill:rest" {
						p.extend(t, "newer", false)
					}
					p.continueAt(t, when)
					p.exerciseRedelivery(t)
				})
			}
		}
	}
}

type redeliveryPlan struct {
	*replyPlan
	target     replyRequest
	second     operator.Record
	checkpoint int
	fill       *fsCase
	control    []fsResult
	dual       bool
}

func (p *redeliveryPlan) secondClearance(t *testing.T) operator.Record {
	var clearance event.RebalanceClearedPayload
	startCheck(t, event.DecodeStrict(p.clearance.Payload, &clearance))
	clearance.AsOf = clearance.AsOf.Add(time.Second)
	record, err := operator.RebalanceCleared(clearance)
	startCheck(t, err)
	return record
}

// extend advances only the independent, unwrapped handler. Probes never
// enter this history or spend input or output numbers (ADR 0030 §1).
func (p *redeliveryPlan) extend(t *testing.T, id string, pending bool) {
	sent := uint64(len(p.inputs) + 1)
	at := p.inputs[sent-2].EventTime.Add(time.Minute)
	if pending {
		p.second = p.secondClearance(t)
		op := p.second.Envelope(sent, p.comp.strategyVersion, p.comp.configurationHash)
		transfers, err := event.DecodeFlexLedger([]byte(ledgerRecord("T2")))
		startCheck(t, err)
		if len(transfers) != 1 || transfers[0].ID != "ibkr-flex:T2" {
			t.Fatal("expected a distinct second transfer")
		}
		tx := transfers[0]
		base := p.comp.configEnvelope
		base.EventTime, base.RecordedAt = tx.Payload.AsOf, tx.Payload.AsOf
		move := conclusionEnvelope(t, base, tx.ID, event.CashMovementEventType, event.CashMovementTransferVersion, tx.Payload)
		move.Source, move.Sequence = event.FlexSource, sent+1
		p.inputs = append(p.inputs, op, move)
	}
	p.send(t, "mark:"+id, event.MarkRecordedEventType, 1, at, event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: 400, Source: "ibkr"}, false)
	p.predictNextReply(t, sent)
}

func (p *replyPlan) predictNextReply(t *testing.T, sent uint64) {
	q := &p.requests[len(p.requests)-1]
	q.sent.Sequence = sent
	var seq uint64
	for _, r := range p.original {
		seq += uint64(len(r.out))
	}
	for _, in := range p.inputs[sent-1:] {
		out, err := p.comp.handler.Apply(t.Context(), in)
		r := captureReply(in, out, err)
		p.checkOutcome(t, r)
		p.original = append(p.original, r)
		q.wire = stampOriginal(t, in, out, &seq)
	}
	q.frame = expectedFrame(t, p.inputs[q.at-1], sent, q.wire, "")
}

func conflictFrame(t *testing.T, id string) []byte {
	refusal := transport.ProtocolError{Code: "decider_failed", CausationID: id,
		Message: fmt.Sprintf("engine: input %s was committed with different content; an input ID names one input, so this one is refused and nothing is recorded", id)}
	return append(startJSON(t, transport.Response{Error: &refusal}), '\n')
}

// Check the raw error independently of ProtocolError's JSON tags (ADR 0027
// §4). A conflict has no applied input. Only a shifted refusal states progress.
func checkRedeliveryError(t *testing.T, frame []byte, requested, applied uint64) {
	t.Helper()
	var response struct {
		Error map[string]json.RawMessage `json:"error"`
	}
	startCheck(t, json.Unmarshal(frame, &response))
	if response.Error == nil {
		t.Fatal("missing error object")
	}
	sequence, present := response.Error["sequence"]
	if applied == 0 || requested == applied {
		if present {
			t.Fatalf("expected sequence to be absent, got %s", sequence)
		}
	} else if !present || string(sequence) != fmt.Sprint(applied) {
		t.Fatalf("expected error sequence %d, got %q", applied, string(sequence))
	}
}

type redeliverySend func(*testing.T, event.Envelope, []byte, uint64) []byte

// The original input fixes reply bytes. Only progress on a refusal
// depends on which allowed sequence was requested (ADR 0027 §4).
func (p *redeliveryPlan) probe(t *testing.T, send redeliverySend, next uint64, first []byte, resumed bool) {
	q := p.target
	r := p.original[q.at-1]
	repeat := func(t *testing.T, seq uint64) {
		in := q.sent
		in.Sequence = seq
		frame := send(t, in, expectedFrame(t, r.input, seq, q.wire, r.reason), next)
		if r.reason != "" {
			checkRedeliveryError(t, frame, seq, q.at)
		}
		if seq == q.sent.Sequence {
			startCheck(t, frameMismatch(first, frame))
		}
	}
	s, a := q.sent.Sequence, q.at
	endpoints := func(t *testing.T) {
		repeat(t, s)
		if s != a {
			repeat(t, a)
			repeat(t, s)
		}
	}
	t.Run("repeat", endpoints)
	conflict := func(t *testing.T, in event.Envelope) {
		frame := send(t, in, conflictFrame(t, in.ID), next)
		checkRedeliveryError(t, frame, in.Sequence, 0)
		endpoints(t)
	}
	sequence := func(name string, n uint64) {
		t.Run("conflict/sequence/"+name, func(t *testing.T) {
			in := q.sent
			in.Sequence = n
			conflict(t, in)
		})
	}
	sequence("below", s-1)
	for n := s + 1; n < a; n++ {
		// Only the open run remembers the sent number. After resume
		// the preceding operator and Flex inputs bound the possible
		// numbers (docs/manual/engine.md, "After a crash").
		if resumed {
			t.Run("repeat/interior", func(t *testing.T) { repeat(t, n) })
		} else {
			sequence("interior", n)
		}
	}
	sequence("above", a+1)
	if next != a+1 {
		sequence("next", next)
	}
	if s != a {
		if p.inputs[s-1].ID != p.clearance.ID || p.inputs[s].ID != "ibkr-flex:T1" {
			t.Fatal("expected the clearance followed by T1")
		}
		for i, id := range []string{"clearance", "T1"} {
			prelude := p.inputs[int(s)-1+i]
			for _, pos := range []string{"next", "recorded"} {
				t.Run("conflict/content/prelude/"+id+"/"+pos, func(t *testing.T) {
					in := p.requests[len(p.requests)-1].sent
					in.ID, in.Sequence = prelude.ID, next
					if pos == "recorded" {
						in.Sequence = prelude.Sequence
					}
					conflict(t, in)
				})
			}
		}
	}
	changes := []string{"correlation", "causation", "recorded_at_1ns", "event_time_1ns"}
	release := q.sent.Type == event.SessionClosedEventType && !p.dual
	switch {
	case p.dual:
		changes = append(changes, "type_only")
	case q.sent.Type == event.MarkRecordedEventType:
		changes = append(changes, "schema_only")
	case release:
		changes = append(changes, "payload", "member_order")
	default:
		changes = append(changes, "payload")
	}
	for _, ep := range []string{"sent", "recorded"} {
		base := q.sent
		if ep == "recorded" {
			if s == a {
				continue
			}
			base.Sequence = a
		}
		for _, change := range changes {
			t.Run("conflict/content/"+ep+"/"+change, func(t *testing.T) {
				conflict(t, changedRequest(t, base, change))
			})
		}
		if release {
			t.Run("repeat/same_instant_offset/"+ep, func(t *testing.T) {
				in := changedRequest(t, base, "same_instant_offset")
				send(t, in, first, next)
			})
		}
	}
	endpoints(t)
}

func (p *redeliveryPlan) exerciseRedelivery(t *testing.T) {
	for _, driver := range []string{"guard", "socket"} {
		t.Run(driver, func(t *testing.T) {
			var frames [2][][]byte
			for i, mode := range []string{"off", "on"} {
				t.Run(mode, func(t *testing.T) {
					frames[i] = p.runRedelivery(t, driver == "socket", mode == "on")
				})
			}
			if frames[0] != nil && frames[1] != nil {
				if len(frames[0]) != len(frames[1]) {
					t.Fatal("different response counts")
				}
				for i, frame := range frames[0] {
					if !bytes.Equal(frame, frames[1][i]) {
						t.Fatalf("writer changed response %d", i)
					}
				}
			}
		})
	}
}

// Change one field of the framed request and prove that undoing only
// that change recovers the control (ADR 0027 §4, ADR 0017).
func changedRequest(t *testing.T, base event.Envelope, change string) event.Envelope {
	t.Helper()
	in := base
	in.Payload = bytes.Clone(base.Payload)
	switch change {
	case "correlation":
		in.CorrelationID = "different:correlation"
	case "schema_only":
		in.SchemaVersion = 2
	case "type_only":
		in.Type = event.SessionCalendarEventType
	case "payload":
		in.Payload = changedPayload(t, base)
		in.PayloadHash = event.HashPayload(in.Payload)
	case "causation":
		in.CausationID = "another:cause"
	case "member_order":
		a, b, ok := bytes.Cut(base.Payload[1:len(base.Payload)-1], []byte(","))
		if !ok || !bytes.HasPrefix(a, []byte(`"period_end":`)) || !bytes.HasPrefix(b, []byte(`"instrument_ids":`)) {
			t.Fatal("expected two close members")
		}
		in.Payload = fmt.Appendf(nil, "{%s,%s}", b, a)
		in.PayloadHash = event.HashPayload(in.Payload)
	case "recorded_at_1ns":
		in.RecordedAt = in.RecordedAt.Add(time.Nanosecond)
	case "event_time_1ns":
		in.EventTime = in.EventTime.Add(time.Nanosecond)
	case "same_instant_offset":
		zone := time.FixedZone("", 3*3600)
		in.RecordedAt, in.EventTime = in.RecordedAt.In(zone), in.EventTime.In(zone)
	default:
		t.Fatal("unknown change")
	}
	var got event.Envelope
	startCheck(t, event.DecodeStrict(startJSON(t, in), &got))
	startCheck(t, got.Validate())
	restored := got
	switch change {
	case "correlation":
		restored.CorrelationID = base.CorrelationID
	case "schema_only":
		var mark event.MarkRecordedPayload
		decodeReplyPayload(t, base, &mark)
		startCheck(t, mark.ValidateSchema(got.SchemaVersion))
		if base.SchemaVersion != 1 || mark.BrokerLast != 0 || mark.BrokerLastSet || mark.Contract != nil {
			t.Fatal("expected a quiet v1 mark without broker evidence")
		}
		restored.SchemaVersion = base.SchemaVersion
	case "type_only":
		validateDualClose(t, got)
		restored.Type = base.Type
	case "payload":
		if got.PayloadHash == base.PayloadHash || bytes.Equal(base.Payload, got.Payload) {
			t.Fatal("unchanged payload or hash")
		}
		restored.Payload, restored.PayloadHash = base.Payload, base.PayloadHash
	case "causation":
		restored.CausationID = base.CausationID
	case "member_order":
		var left, right event.SessionClosedPayload
		startCheck(t, event.DecodeStrict(base.Payload, &left))
		startCheck(t, event.DecodeStrict(got.Payload, &right))
		startCheck(t, left.Validate())
		startCheck(t, right.Validate())
		if !reflect.DeepEqual(left, right) || base.PayloadHash == got.PayloadHash || bytes.Equal(base.Payload, got.Payload) {
			t.Fatal("expected equal closes with distinct bytes and hashes")
		}
		restored.Payload, restored.PayloadHash = base.Payload, base.PayloadHash
	case "recorded_at_1ns", "event_time_1ns":
		a, b := base.EventTime, got.EventTime
		if change == "recorded_at_1ns" {
			a, b = base.RecordedAt, got.RecordedAt
			restored.RecordedAt = a
		} else {
			restored.EventTime = a
		}
		if a.Unix() != b.Unix() || b.Sub(a) != time.Nanosecond {
			t.Fatal("expected a nanosecond within one second")
		}
	case "same_instant_offset":
		for _, pair := range [][2]time.Time{{base.RecordedAt, got.RecordedAt}, {base.EventTime, got.EventTime}} {
			if !pair[0].Equal(pair[1]) || bytes.Equal(startJSON(t, pair[0]), startJSON(t, pair[1])) {
				t.Fatal("expected distinct spellings of one instant")
			}
		}
		restored.RecordedAt, restored.EventTime = base.RecordedAt, base.EventTime
	}
	if reflect.DeepEqual(base, got) || !reflect.DeepEqual(restored, base) {
		t.Fatalf("unexpected differences for %s", change)
	}
	return got
}

func (p *redeliveryPlan) continueAt(t *testing.T, when string) {
	p.checkpoint = len(p.requests)
	if when == "immediate" {
		for p.requests[p.checkpoint-1].at > p.target.at {
			p.checkpoint--
		}
	}
	p.extend(t, "fresh", p.clearance.ID != "")
}

// Probe either accepted fill or the refusal. The middle fill remains
// the sole refusal and the accepted remainder must complete the order
// exactly once (ADR 0030 §§1–3).
func redeliveryFills(t *testing.T, strategy, targetID string, sell bool) *redeliveryPlan {
	c, order := fsReleased(t, strategy, sell)
	one := event.QuantityUnits(order.QuantityScale)
	if order.Quantity <= one {
		t.Fatal("expected an order of more than one share")
	}
	at := c.last().EventTime.Add(time.Minute)
	c.fill(t, order, "part", one, at)
	unknown := order
	unknown.ClientOrderID = "tw-unknown"
	c.fill(t, unknown, "unknown", one, at.Add(time.Minute))
	c.fill(t, order, "rest", order.Quantity-one, at.Add(2*time.Minute))
	c.plain = true
	c.diagnostic = "targetweight: execution.fill fill:unknown: risklimit: report names order tw-unknown, which the gate never released"
	if strategy == "momentum" {
		c.diagnostic = "targetweight: execution.fill fill:unknown names order tw-unknown, which this run never released"
	}
	p := &redeliveryPlan{replyPlan: &replyPlan{startFixture: c.startFixture, comp: c.comp, inputs: fsCopy(c.inputs)}, fill: c}
	startCheck(t, armApproval(p.comp.handler, &p.approval))
	var seq uint64
	for i, in := range c.inputs {
		out, err := p.comp.handler.Apply(t.Context(), in)
		if in.ID == c.target().ID {
			if failed := c.checkCause(t, err); failed != nil {
				t.Fatalf("refusal stopped run: %v", failed)
			}
		} else {
			startCheck(t, err)
		}
		result := captureReply(in, out, err)
		p.original = append(p.original, result)
		p.control = append(p.control, fsResult{input: in, out: result.out, err: err})
		wire := stampOriginal(t, in, out, &seq)
		if i < c.startup() {
			continue
		}
		if err != nil {
			wire = nil
		}
		req := replyRequest{sent: in, at: in.Sequence, wire: wire, frame: expectedFrame(t, in, in.Sequence, wire, result.reason)}
		p.requests = append(p.requests, req)
		if in.ID == targetID {
			p.target = req
		}
	}
	if p.target.sent.ID != targetID {
		t.Fatalf("missing fill %s", targetID)
	}
	return p
}

func (p *redeliveryPlan) predicted(t *testing.T, enabled bool) []journal.Entry {
	if p.fill == nil {
		return p.entries(t, enabled)
	}
	want := p.fill.expected(t, p.control, enabled)
	seq := uint64(len(want) - len(p.fill.inputs))
	for _, mark := range p.inputs[len(p.fill.inputs):] {
		want = append(want, journal.Entry{Kind: journal.KindInput, Envelope: mark})
		if !enabled {
			continue
		}
		state, err := p.fill.state(mark, false)
		startCheck(t, err)
		d := conclusionEnvelope(t, mark, fmt.Sprintf("account-state:%d", mark.Sequence), event.AccountStateEventType, 1, state)
		want = append(want, journal.Entry{Kind: journal.KindDecision, Envelope: stampOriginal(t, mark, []event.Envelope{d}, &seq)[0]})
	}
	return want
}

func changedPayload(t *testing.T, base event.Envelope) []byte {
	switch base.Type {
	case event.SessionClosedEventType:
		var p event.SessionClosedPayload
		startCheck(t, event.DecodeStrict(base.Payload, &p))
		p.InstrumentIDs = []string{"OTHER"}
		return startJSON(t, p)
	case event.OrderLifecycleEventType:
		var p event.LimitOrderLifecyclePayload
		decodeReplyPayload(t, base, &p)
		p.OrderID = "order:11:8"
		return startJSON(t, p)
	case event.ReconciliationEventType:
		var p event.ReconciliationPayload
		decodeReplyPayload(t, base, &p)
		p.ReconciliationID = "other"
		return startJSON(t, p)
	case event.FillEventType:
		var p event.TargetWeightFillPayload
		decodeReplyPayload(t, base, &p)
		p.Commission = 1
		return startJSON(t, p)
	case event.CompletedBarEventType:
		var p event.CompletedBarAdjustedPayload
		startCheck(t, event.DecodeStrict(base.Payload, &p))
		p.Adjusted.Volume = 2e6
		return startJSON(t, p)
	default:
		t.Fatalf("no content case for %s", base.Type)
		return nil
	}
}

// A single marketdata payload can pass either v1 decoder. Keep the
// ordinary two-member close separate for the byte-order test (ADR 0015).
func dualClose(t *testing.T, p *replyPlan) {
	momentumRelease(t, p)
	last := &p.inputs[len(p.inputs)-1]
	calendar := p.inputs[2]
	if calendar.Type != event.SessionCalendarEventType {
		t.Fatal("missing calendar")
	}
	last.Payload = fmt.Appendf(nil, "%s,%s", last.Payload[:len(last.Payload)-1], calendar.Payload[1:])
	last.PayloadHash = event.HashPayload(last.Payload)
	validateDualClose(t, *last)
	q := &p.requests[len(p.requests)-1]
	q.sent = *last
}

// Match targetweight.decodeAt, which accepts extra members at both
// market input types. The envelope and its hash must still validate.
func validateDualClose(t *testing.T, in event.Envelope) {
	if in.SchemaVersion != 1 || event.SessionCalendarSchemaVersion != 1 || event.SessionClosedSchemaVersion != 1 || in.Source != sourceMarketData {
		t.Fatal("expected marketdata v1")
	}
	var closePayload event.SessionClosedPayload
	var calendar event.SessionCalendarPayload
	startCheck(t, json.Unmarshal(in.Payload, &closePayload))
	startCheck(t, json.Unmarshal(in.Payload, &calendar))
	startCheck(t, closePayload.Validate())
	startCheck(t, calendar.Validate())
}

// TestStateRedeliveryAfterResume checks that a replayed group answers
// repeats and conflicts without another Apply, state or write (ADR 0027
// §§4–5 and ADR 0030 §1).
func TestStateRedeliveryAfterResume(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		setup                 func(*testing.T, *replyPlan)
		sent, applied, stored uint64
	}{
		{"boost_dry", boostRelease, 6, 6, 6},
		{"operator_flex", shiftedRelease, 5, 7, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &redeliveryPlan{replyPlan: &replyPlan{startFixture: firstFixture(t, "boost", "config")}}
			p.comp = p.compose(t)
			p.inputs = []event.Envelope{p.comp.configEnvelope}
			tc.setup(t, p.replyPlan)
			p.freeze(t)
			p.checkNumbers(t, tc.sent, tc.applied, 2, tc.stored)
			p.checkResume(t)
		})
	}
}

func (p *redeliveryPlan) checkResume(t *testing.T) {
	p.target = p.requests[len(p.requests)-1]

	first := &replyProbe{plan: p.replyPlan, enabled: true}
	o := p.isolated(t)
	if p.clearance.ID != "" {
		o.logPath, o.cashLedger = instanceDirs(t, "joint")
		o.operatorDir = filepath.Join(t.TempDir(), "operator")
		makeOperatorInbox(t, o.operatorDir)
	}
	frames := first.direct(t, o, false)
	first.check(t, o, false)
	reply := frames[len(frames)-1]
	startCheck(t, frameMismatch(p.target.frame, reply))
	source := readFile(t, o.logPath)
	recovery := readStart(t, source, false, false)

	r := p.writerRun(t)
	r.want = p.predicted(t, true)
	if p.clearance.ID != "" {
		r.opts.resumePath = o.logPath
		r.opts.logPath = filepath.Join(filepath.Dir(o.logPath), "run-2.log")
		r.opts.cashLedger = o.cashLedger
		// A restarted engine is pointed at the same operator inbox, so the
		// first clearance's record and its notes stay beside the second.
		r.opts.operatorDir = o.operatorDir
		p.second = p.secondClearance(t)
	}
	firstInbox := inboxFiles(t, r.opts.operatorDir)
	r.withGuard(t, &recovery, func(t *testing.T) {
		startCheck(t, resumeRun(t.Context(), r.engine, r.rec, recovery))
		// Resume delivers nothing again (ADR 0027 §4): the first
		// clearance's record and notes are as the first run left them.
		if !maps.Equal(firstInbox, inboxFiles(t, r.opts.operatorDir)) {
			t.Fatal("resume changed the first run's operator inbox")
		}
		r.queueSecond(t)
		before := r.evidence(t)
		if !bytes.Equal(before.raw, source) || before.groups[len(before.groups)-1].Sent != 0 {
			t.Fatal("resume must reproduce the original log without a sent sequence")
		}
		p.probe(t, func(t *testing.T, in event.Envelope, want []byte, next uint64) []byte {
			t.Helper()
			got := r.exchange(t, in, nil, next)
			startCheck(t, frameMismatch(want, got))
			before.unchanged(t, r.evidence(t), in)
			return got
		}, before.next, reply, true)
	})
	r.check(t, r.opts, false)
}

// TestStateRepeatedExecution compares the handler's books with a run
// without the repeat, independently of the builder's report (ADR 0019,
// ADR 0026 point 2 and ADR 0030 §2).
func TestStateRepeatedExecution(t *testing.T) {
	for _, strategy := range []string{"boost", "momentum"} {
		t.Run(strategy, func(t *testing.T) {
			c, order := fsReleased(t, strategy, false)
			one := event.QuantityUnits(order.QuantityScale)
			if order.Quantity <= one {
				t.Fatal("need a partial fill")
			}
			at := c.last().EventTime.Add(time.Minute)
			c.fill(t, order, "part", one, at)
			first := c.last()
			c.fill(t, order, "rest", order.Quantity-one, at.Add(time.Minute))
			// The unwrapped handler sees each execution once. Compare after
			// the remainder, when both handlers have closed the buy and only
			// actual spending counts against the budget (ADR 0026, point 2).
			once := c.comp.handler
			startCheck(t, armApproval(once, &c.approval))
			for _, in := range fsCopy(c.inputs) {
				_, err := once.Apply(t.Context(), in)
				startCheck(t, err)
			}

			repeat := first
			repeat.ID = "fill:repeat"
			repeat.Sequence++
			c.inputs = slices.Insert(c.inputs, len(c.inputs)-1, repeat)
			c.inputs[len(c.inputs)-1].Sequence++
			c.fill(t, order, "extra", one, at.Add(2*time.Minute))

			p := &redeliveryPlan{replyPlan: &replyPlan{startFixture: c.startFixture}, fill: c}
			r := p.writerRun(t)
			r.sink.recordOnly = true
			r.withGuard(t, nil, func(t *testing.T) {
				for _, in := range c.inputs[:first.Sequence-1] {
					_, err := r.engine.Apply(t.Context(), in)
					startCheck(t, err)
				}
				for _, in := range c.inputs[first.Sequence-1:] {
					reason := ""
					if in.ID == "fill:extra" {
						reason = fmt.Sprintf("targetweight: execution.fill fill:extra: risklimit: fill execution:extra takes order %s past its %s shares",
							order.ClientOrderID, event.FormatQuantity(order.Quantity, order.QuantityScale))
						if strategy == "momentum" {
							reason = fmt.Sprintf("targetweight: execution.fill fill:extra reports on order %s, which is already terminal", order.ClientOrderID)
						}
					}
					frame := r.exchange(t, in, nil, in.Sequence+1)
					if err := frameMismatch(expectedFrame(t, in, in.Sequence, nil, reason), frame); err != nil {
						t.Fatalf("%s: %v", in.ID, err)
					}
					if in.ID == "fill:rest" && !reflect.DeepEqual(r.Handler, once) {
						t.Fatal("handler state (including books and buy budget) differs after the remainder from the run without the repeat")
					}
				}
			})
			startCheck(t, r.defect)
			recorded := r.snapshot(t, journal.Committed{})
			if len(recorded.groups) != len(c.inputs) {
				t.Fatalf("got %d groups, want %d", len(recorded.groups), len(c.inputs))
			}
			for _, in := range c.inputs[first.Sequence-1:] {
				group := recorded.groups[in.Sequence-1]
				compareStartEnvelope(t, group.Input, in)
				if !group.WritesAccountState || len(group.Decisions) == 0 {
					t.Fatalf("missing state for %s", in.ID)
				}
				last := group.Decisions[len(group.Decisions)-1]
				s, err := event.DecodeAccountState(last.Payload, last.SchemaVersion)
				startCheck(t, err)
				if last.Type != event.AccountStateEventType || s.InputID != in.ID || s.InputSequence != in.Sequence {
					t.Fatalf("wrong state for %s", in.ID)
				}
				if in.ID != repeat.ID {
					c.checkFill(t, in, s, []string{order.ClientOrderID})
					continue
				}
				report := s.Report
				if report == nil || report.Outcome != "repeated" || !slices.Equal(report.ClientOrderIDs, []string{order.ClientOrderID}) ||
					report.OriginalInputID == nil || *report.OriginalInputID != first.ID ||
					report.ExecutionID == nil || *report.ExecutionID != "execution:part" || len(s.Fills) != 0 {
					t.Fatalf("want repeat of %s without credit, got %+v, fills %+v", first.ID, report, s.Fills)
				}
			}
		})
	}
}

// inboxFiles reads every file in an operator inbox and its notes folder;
// an empty path (no operator inbox) reads nothing.
func inboxFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if dir == "" {
		return files
	}
	for _, d := range []string{dir, operatorNotesDir(dir)} {
		entries, err := os.ReadDir(d)
		startCheck(t, err)
		for _, e := range entries {
			path := filepath.Join(d, e.Name())
			files[path] = string(readFile(t, path))
		}
	}
	return files
}
