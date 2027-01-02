package targetweight

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
)

var reportAt = refusalAt.Add(time.Second + 123456789*time.Nanosecond)

const boostSellReportStop = "cannot state how an applied venue status changes a Boost sell reservation (ADR 0030 §2)"

func TestBoostReportManual(t *testing.T) {
	raw, err := os.ReadFile("../../docs/manual/engine.md")
	if err != nil {
		t.Fatal(err)
	}
	manual := strings.Join(strings.Fields(string(raw)), " ")
	if strings.Contains(manual, "a fill, a clearance, an applied retirement") {
		t.Error("the manual still lists every Boost clearance as a construction failure")
	}
	for _, restriction := range []string{
		boostSellReportStop, "cannot state rejected Boost orders",
		boostOpenOrderStop,
		"each refused status or clearance", "each applied status or clearance",
		"an undecided order released with `send=true`",
	} {
		if !strings.Contains(manual, restriction) {
			t.Errorf("missing Boost report restriction %q", restriction)
		}
	}
}

func venueInput(t *testing.T, r *laterRun, o event.StateOrder, id, status, venue string, at time.Time) event.Envelope {
	t.Helper()
	p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
		Quantity: o.Quantity, LimitPrice: o.LimitPrice, OrderID: venue, Status: status, OccurredAt: at, Message: "fixture"}
	in := reportOf(t, r.Handler, id, event.OrderLifecycleEventType, p.SchemaVersion(), p)
	in.Source, in.EventTime, in.RecordedAt = r.cfg.Adapter, at.UTC(), at.UTC()
	return in
}

func clearanceInput(t *testing.T, r *laterRun, o event.StateOrder) event.Envelope {
	t.Helper()
	p := event.RebalanceClearedPayload{AccountID: o.AccountID, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "never sent", AsOf: reportAt}
	in := reportOf(t, r.Handler, "clear", event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, p)
	in.Source, in.EventTime, in.RecordedAt = operator.Source, reportAt, reportAt
	return in
}

func reportClose(t *testing.T, r *laterRun) event.Envelope {
	in := orderClose(t, r)
	in.ID = "session:next"
	replaceOrderPayload(t, &in, event.SessionClosedPayload{PeriodEnd: refusalAt.Add(24 * time.Hour), InstrumentIDs: []string{"SPY"}})
	return in
}

// The slot witnesses only this call. Compare the refusal marks and the next
// session's decisions too, since applications themselves emit nothing (ADR 0030 §1).
func TestBoostAppliedEvidence(t *testing.T) {
	for _, kind := range []string{"submitted", "cancel-pending", "canceled", "clear"} {
		t.Run(kind, func(t *testing.T) {
			a, b := paperBuy.committed(t), paperBuy.committed(t)
			o := paperBuy.want(a)
			in := venueInput(t, a, o, "venue", kind, "A", reportAt)
			if kind == "clear" {
				in = clearanceInput(t, a, o)
			}
			bad := o
			bad.Quantity--
			for i, input := range []event.Envelope{in, venueInput(t, a, bad, "bad", "canceled", "A", reportAt), laterInput(t, a.Handler, "refused_clearance"), laterInput(t, a.Handler, "bar"), reportClose(t, a)} {
				input.Sequence = uint64(7 + i)
				ev := &acceptance{}
				x, ex := a.Handler.Apply(context.WithValue(t.Context(), acceptanceKey{}, ev), input)
				y, ey := b.Handler.Apply(t.Context(), input)
				xb, xe := json.Marshal(x)
				yb, ye := json.Marshal(y)
				if xe != nil || ye != nil || !bytes.Equal(xb, yb) || fmt.Sprint(ex) != fmt.Sprint(ey) {
					t.Fatalf("%s: decisions differ with slot: %s %v vs %s %v", input.ID, xb, ex, yb, ey)
				}
				if (i == 0 && ex != nil) || (i == 4 && len(x) == 0) || ev.proves(a.Handler, input) != (i == 0) || ev.proves(b.Handler, input) {
					t.Fatalf("%s: wrong evidence or outcome: %v", input.ID, ex)
				}
				other := input
				other.ID += ":other"
				if ev.proves(a.Handler, other) {
					t.Fatal("accepted another ID")
				}
				other = input
				other.Payload = append(bytes.Clone(input.Payload), ' ')
				if ev.proves(a.Handler, other) {
					t.Fatal("accepted other bytes with stale hash")
				}
				ev.ended = true
				if ev.proves(a.Handler, input) {
					t.Fatal("accepted expired evidence")
				}
			}
		})
	}
}

// Each step states the complete replacement expected for this input. The
// recorder must reproduce it from the durable prefix alone (ADR 0030 §§2, 4).
type reportStep struct {
	in      event.Envelope
	refusal string
	report  *event.StateReport
	change  func(*event.StateOrder)
}

func appliedStep(in event.Envelope, cid string, change func(*event.StateOrder)) reportStep {
	return reportStep{in: in, report: &event.StateReport{Outcome: "applied", ClientOrderIDs: []string{cid}, PossibleVenueOrderIDs: []string{}}, change: change}
}

func refusedStep(in event.Envelope, reason string, all bool, ids ...string) reportStep {
	mark := "input-refused:" + in.ID
	s := reportStep{in: in, refusal: reason, report: &event.StateReport{Outcome: "refused", RefusalDecisionID: &mark, ClientOrderIDs: []string{}, PossibleVenueOrderIDs: append([]string{}, ids...), AllEarlierReleases: all}}
	if len(ids) > 0 {
		s.change = func(o *event.StateOrder) {
			o.PossibleNamingInputIDs = append(slices.Clone(o.PossibleNamingInputIDs), in.ID)
			slices.Sort(o.PossibleNamingInputIDs)
		}
	}
	return s
}

func firstAck(in event.Envelope, status string) func(*event.StateOrder) {
	return func(o *event.StateOrder) {
		o.FirstAcknowledgement = &event.StateAcknowledgement{InputID: in.ID, At: reportAt}
		o.VenueID = new("A")
		if status == "canceled" {
			o.End = &event.StateOrderEnd{CauseID: in.ID, Status: status, EndedAt: reportAt}
		}
	}
}

func clearedStep(in event.Envelope, cid string) reportStep {
	return appliedStep(in, cid, func(o *event.StateOrder) {
		o.End = &event.StateOrderEnd{CauseID: in.ID, Status: "cleared", EndedAt: reportAt}
		o.OwnerClearanceID = new(in.ID)
	})
}

type reportRun struct {
	f       orderFixture
	r       *laterRun
	order   event.StateOrder
	next    uint64
	working bool
}

func beginReports(t *testing.T, f orderFixture) reportRun {
	t.Helper()
	r := f.committed(t)
	return reportRun{f: f, r: r, order: f.want(r), next: 7}
}

func (s reportRun) resume(t *testing.T) reportRun {
	t.Helper()
	s.r = s.f.resume(t, s.r.log.Bytes())
	return s
}

func (s reportRun) mark(t *testing.T) reportStep {
	in := orderMark(t, s.r)
	in.ID = fmt.Sprintf("mark:%d", s.next)
	replaceOrderPayload(t, &in, event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, AsOf: refusalAt.Add(time.Duration(s.next) * time.Second), Source: event.AdapterIBKR})
	return reportStep{in: in}
}

func (s *reportRun) apply(t *testing.T, step reportStep) {
	t.Helper()
	r, o := s.r, &s.order
	in := step.in
	in.Sequence = s.next
	s.next++
	got, reason := r.commitBook(t, in)
	if (reason == "") != (step.refusal == "") || !strings.Contains(reason, step.refusal) {
		t.Fatalf("%s: got reason %q, want %q", in.ID, reason, step.refusal)
	}
	replace := o.Delivery == "committed" || step.change != nil
	if o.Delivery == "committed" {
		o.Delivery, o.ReleasingInputID = "released", new(in.ID)
	}
	if step.change != nil {
		step.change(o)
	}
	want := s.f.expected(r, in)
	want.Report = step.report
	want.Orders = []event.StateOrder{}
	if replace {
		want.Orders = append(want.Orders, *o)
	}
	cid := o.ClientOrderID
	v := undecidedOrder{id: cid}
	watch := &watched{order: r.released[cid]}
	if o.VenueID != nil {
		v.venueID = *o.VenueID
		watch.venueID = *o.VenueID
	}
	if o.End != nil && o.OwnerClearanceID == nil {
		watch.status, watch.endedAt = o.End.Status, o.End.EndedAt
	}
	var working, undecided []undecidedOrder
	var cleared []string
	if o.OwnerClearanceID != nil {
		cleared = []string{cid}
	}
	if o.End == nil && s.working {
		working = []undecidedOrder{v}
	}
	if o.End == nil && !s.working {
		undecided = []undecidedOrder{v}
	} else {
		want.Strategy.Boost.UndecidedOrderIDs = []string{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: state differs\ngot  %#v report %+v\nwant %#v report %+v", in.ID, got, got.Report, want, want.Report)
	}
	named := o.VenueID != nil || len(o.PossibleNamingInputIDs) > 0
	if !reflect.DeepEqual(r.watch, watch) || !slices.Equal(r.working, working) || !slices.Equal(r.verdicts.undecided, undecided) || !slices.Equal(r.cleared, cleared) || r.named[cid] != named || r.verdicts.Rejections() != 0 {
		t.Fatalf("%s: unexpected handler watch, working, undecided, clearance, naming or verdict", in.ID)
	}
	if s.f == paperSell {
		q, ok := r.gate.UnlistedPendingSell(cid, "SPY")
		if !ok || q != 22 || r.gate.PendingSells("SPY") != 22 {
			t.Fatal("lost sell reservation")
		}
	}
}

func (s reportRun) check(t *testing.T, steps ...reportStep) {
	t.Helper()
	for _, step := range steps {
		resumed := s.resume(t)
		s.apply(t, step)
		resumed.apply(t, step)
		if !bytes.Equal(s.r.log.Bytes(), resumed.r.log.Bytes()) {
			t.Fatalf("%s diverged after resume", step.in.ID)
		}
	}
	t.Run("replay", func(t *testing.T) { s.resume(t) })
	t.Run("resume_then_next", func(t *testing.T) {
		resumed := s.resume(t)
		mark := s.mark(t)
		s.apply(t, mark)
		resumed.apply(t, mark)
		if !bytes.Equal(s.r.log.Bytes(), resumed.r.log.Bytes()) {
			t.Fatal("mark diverged after resume")
		}
	})
}

// A rejected construction must leave the same recoverable prefix on a
// retry, including when delivery has already advanced (ADR 0030 §§1, 4).
func (s reportRun) fail(t *testing.T, in event.Envelope, want string, fault orderFault, swap *event.Envelope) {
	t.Helper()
	s.failWith(t, in, want, fault, func(r *laterRun) {
		if swap != nil {
			r.writer.inner = &swapHandler{boostOpeningProbe: r.boostOpeningProbe, swap: map[string]event.Envelope{in.ID: *swap}}
		}
	})
}

func (s reportRun) failWith(t *testing.T, in event.Envelope, want string, fault orderFault, decorate func(*laterRun)) {
	t.Helper()
	in.Sequence = s.next
	retry, valid := s.resume(t), s.resume(t)
	for _, r := range []*laterRun{s.r, retry.r} {
		decorate(r)
		failOrder(t, r, in, want, fault)
	}
	if s.r.construction.Error() != retry.r.construction.Error() {
		t.Fatal("failure changed after replay")
	}
	after := s.resume(t)
	mark := valid.mark(t)
	after.apply(t, mark)
	valid.apply(t, mark)
	if !bytes.Equal(after.r.log.Bytes(), valid.r.log.Bytes()) {
		t.Fatal("failure changed continuation")
	}
}

func editReport(in event.Envelope, from, to string) event.Envelope {
	in.Payload = bytes.Replace(in.Payload, []byte(from), []byte(to), 1)
	in.PayloadHash = event.HashPayload(in.Payload)
	return in
}

func testReportAck(t *testing.T) {
	t.Run("interleaved", testReportInterleaved)
	for _, kind := range []string{"venue_tracked_collision", "venue_historical_reuse"} {
		t.Run(kind, func(t *testing.T) { testReportPair(t, kind) })
	}
	for _, kind := range strings.Fields(`
 next_input after_mark submitted_then_canceled cancel_pending canceled_first canceled_next_input
 drop_second drop_after_end swap_later swap_terminal_id
 swap_time swap_submitted repeat_submitted submitted_after_end terminal_again terminal_later terminal_earlier
 after_end venue_changed_terminal venue_changed_open venue_changed_ack invalid_after_end invalid_first invalid_after_accept
 surrogate precision key_case order_key_case offset source extra_decision tolerance not_counted
 sell_refused sell_submitted sell_cancel_pending sell_invalid_first next_decision`) {
		t.Run(kind, func(t *testing.T) {
			f := paperBuy
			if strings.HasPrefix(kind, "sell_") {
				f = paperSell
			}
			s := beginReports(t, f)
			o, cid := s.order, s.order.ClientOrderID
			venue := func(status string) event.Envelope { return venueInput(t, s.r, o, "first", status, "A", reportAt) }
			first := func(status string) reportStep { in := venue(status); return appliedStep(in, cid, firstAck(in, status)) }
			canceled, submitted := first("canceled"), first("submitted")
			switch kind {
			case "next_input":
				s.check(t, submitted)
			case "after_mark":
				s.check(t, s.mark(t), submitted)
			case "cancel_pending":
				s.working = true
				s.check(t, first("cancel-pending"))
			case "canceled_first":
				s.check(t, s.mark(t), canceled)
			case "canceled_next_input":
				s.check(t, canceled)
			case "drop_second", "drop_after_end":
				prefix := submitted
				if kind == "drop_after_end" {
					prefix = canceled
				}
				s.apply(t, prefix)
				in := venue("submitted")
				in.ID, in.Sequence = "second", s.next
				for _, r := range []*laterRun{s.r, s.resume(t).r} {
					r.writer.inner = &forgingHandler{Handler: r.Handler, apply: func(context.Context, event.Envelope) ([]event.Envelope, error) {
						return nil, nil
					}}
					r.failBook(t, in, "applied Boost input evidence disagrees")
				}
			case "swap_later":
				s.apply(t, submitted)
				in := venue("submitted")
				in.ID = "second"
				other := editReport(in, `"fixture"`, `"substitute"`)
				s.fail(t, in, "applied Boost input evidence disagrees", nil, &other)
			case "swap_terminal_id":
				other := canceled.in
				other.ID = "other"
				s.fail(t, canceled.in, "applied Boost input evidence disagrees", nil, &other)
			case "repeat_submitted":
				in := venue("submitted")
				in.ID = "second"
				s.check(t, submitted, appliedStep(in, cid, nil))
			case "submitted_then_canceled", "venue_changed_ack", "invalid_after_accept":
				a, status, id := submitted, "canceled", "A"
				if kind == "venue_changed_ack" {
					id = "B"
				}
				if kind == "invalid_after_accept" {
					s.working = true
					a, status = first("cancel-pending"), "invalid"
				}
				at := reportAt.Add(time.Second)
				in := venueInput(t, s.r, o, "second", status, id, at)
				s.check(t, a, appliedStep(in, cid, func(o *event.StateOrder) { o.End = &event.StateOrderEnd{CauseID: in.ID, Status: status, EndedAt: at} }))
			case "terminal_again", "terminal_later", "terminal_earlier", "after_end", "venue_changed_terminal", "venue_changed_open", "invalid_after_end", "submitted_after_end":
				status, id, at := "canceled", "A", reportAt
				switch kind {
				case "terminal_later":
					at = at.Add(time.Second)
				case "terminal_earlier":
					at = at.Add(-time.Second)
				case "after_end":
					status = "cancel-pending"
				case "submitted_after_end":
					status = "submitted"
				case "venue_changed_terminal":
					id = "B"
				case "venue_changed_open":
					id, status = "B", "cancel-pending"
				case "invalid_after_end":
					status = "invalid"
				}
				s.check(t, canceled, appliedStep(venueInput(t, s.r, o, "second", status, id, at), cid, nil))
			case "swap_time", "swap_submitted":
				status, want := "canceled", "watched Boost order disagrees"
				if kind == "swap_submitted" {
					status, want = "submitted", "applied Boost input evidence disagrees"
				}
				other := venueInput(t, s.r, o, "first", status, "A", reportAt.Add(time.Nanosecond))
				s.fail(t, venue(status), want, nil, &other)
			case "invalid_first", "sell_invalid_first":
				s.fail(t, venue("invalid"), "cannot state rejected Boost orders", nil, nil)
			case "sell_refused", "sell_submitted", "sell_cancel_pending":
				status := map[string]string{"sell_refused": "canceled", "sell_submitted": "submitted", "sell_cancel_pending": "cancel-pending"}[kind]
				s.fail(t, venue(status), boostSellReportStop, nil, nil)
			case "offset":
				canceled.in = venueInput(t, s.r, o, "first", "canceled", "A", reportAt.In(time.FixedZone("EST", -5*3600)))
				s.check(t, canceled)
			case "tolerance":
				o.LimitPrice += event.LimitPriceTolerance / 2
				s.check(t, first("canceled"))
			case "surrogate":
				s.fail(t, editReport(canceled.in, `"A"`, `"\udc00"`), "lone surrogate", nil, nil)
			case "precision":
				s.fail(t, editReport(canceled.in, "123456789Z", "1234567891Z"), "occurred_at", nil, nil)
			case "key_case":
				s.fail(t, editReport(canceled.in, "occurred_at", "Occurred_At"), "occurred_at", nil, nil)
			case "order_key_case":
				s.fail(t, editReport(canceled.in, `"order_id"`, `"Order_ID"`), "order_id", nil, nil)
			case "source":
				canceled.in.Source = "marketdata"
				s.fail(t, canceled.in, "configured adapter", nil, nil)
			case "extra_decision":
				s.fail(t, canceled.in, "unexpected decisions", extraReportDecision, nil)
			case "not_counted":
				s.fail(t, canceled.in, "not counted", uncountedReport, nil)
			case "next_decision":
				s.apply(t, canceled)
				s.failNextClose(t, "named", venueHistoryStop)
			default:
				t.Fatal(kind)
			}
		})
	}
}

func extraReportDecision(_ *laterRun, x *StateResult) { x.Decisions = []event.Envelope{x.Input} }
func uncountedReport(r *laterRun, _ *StateResult)     { r.counted = false }

func TestBoostOrderReports(t *testing.T) {
	t.Run("ack", testReportAck)
	t.Run("l4w", testRefusedCancel)
	t.Run("l5w", testNamedSell)
	t.Run("clear", testOrderClearance)
	t.Run("naming", testReportNaming)
}

func (s reportRun) badCancel(t *testing.T, id string) reportStep {
	o := s.order
	o.Quantity--
	return refusedStep(venueInput(t, s.r, o, id, "canceled", "A", reportAt), "was released as", false, o.ClientOrderID)
}

// Once the order is acknowledged, another submission leaves its history
// unchanged. The writer must still detect a decorator that returns only
// the second of two handler results in one call (ADR 0030 §§1, 4).
func TestBoostDuplicateReportCalls(t *testing.T) {
	for _, kind := range []string{"submitted_twice", "refused_then_applied", "applied_then_refused"} {
		t.Run(kind, func(t *testing.T) {
			s := beginReports(t, paperBuy)
			ack := venueInput(t, s.r, s.order, "ack", "submitted", "A", reportAt)
			s.apply(t, appliedStep(ack, s.order.ClientOrderID, firstAck(ack, "submitted")))

			submitted := venueInput(t, s.r, s.order, "report", "submitted", "A", reportAt)
			refused := s.badCancel(t, submitted.ID)
			first, second := submitted, submitted
			want := "applied Boost input evidence disagrees"
			switch kind {
			case "refused_then_applied":
				first = refused.in
			case "applied_then_refused":
				second = refused.in
				want = "refused Boost input evidence disagrees"
			}
			first.Sequence = s.next
			s.failWith(t, second, want, nil, func(r *laterRun) {
				r.writer.inner = &forgingHandler{Handler: r.Handler, apply: func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					out, err := r.Handler.Apply(ctx, first)
					if kind == "refused_then_applied" {
						if err == nil || !strings.Contains(err.Error(), refused.refusal) || len(out) != 1 {
							t.Fatalf("expected refused first call, got %d decisions, %v", len(out), err)
						}
					} else if err != nil || len(out) != 0 {
						t.Fatalf("expected applied first call, got %d decisions, %v", len(out), err)
					}
					return r.Apply(ctx, in)
				}}
			})
		})
	}
}

func (s reportRun) retire(t *testing.T) reportStep {
	typ, v, p := retirementOf(s.r.released[s.order.ClientOrderID])
	in := reportOf(t, s.r.Handler, "retire", typ, v, p)
	in.Source = s.r.cfg.Adapter
	return refusedStep(in, "which a venue has named or reported executed, in a record read or refused", false)
}

// A genuine refusal mark can describe a different payload with the same
// input ID and envelope times. Require evidence from this call (ADR 0030 §1).
func TestBoostRefusedReportEvidence(t *testing.T) {
	const want = "refused Boost input evidence disagrees"
	t.Run("cancel", func(t *testing.T) {
		s := beginReports(t, paperBuy)
		in := venueInput(t, s.r, s.order, "cancel", "canceled", "A", reportAt)
		other := s.badCancel(t, in.ID).in
		other.PayloadHash = in.PayloadHash
		s.fail(t, in, want, nil, &other)
	})
	t.Run("clearance", func(t *testing.T) {
		s := beginReports(t, paperBuy)
		in := clearanceInput(t, s.r, s.order)
		other := editReport(in, s.order.AccountID, "other")
		s.fail(t, in, want, nil, &other)
	})
	t.Run("schema", func(t *testing.T) {
		s := beginReports(t, paperBuy)
		in := clearanceInput(t, s.r, s.order)
		other := in
		other.SchemaVersion++
		s.fail(t, in, want, nil, &other)
	})
	t.Run("before_release", func(t *testing.T) {
		r := laterStart{mode: event.TradingModePaper}.start(t, nil)
		in := laterInput(t, r.Handler, "refused_lifecycle")
		in.Sequence = 3
		other := editReport(in, "order:11:7", "order:11:8")
		r.writer.inner = &swapHandler{boostOpeningProbe: r.boostOpeningProbe, swap: map[string]event.Envelope{in.ID: other}}
		failOrder(t, r, in, want, nil)
	})
}

func testReportMarks(t *testing.T, clearance bool) {
	for _, kind := range []string{"missing", "extra", "mismatched", "reason"} {
		t.Run(kind, func(t *testing.T) {
			s := beginReports(t, paperBuy)
			in := s.badCancel(t, "bad").in
			if clearance {
				in = laterInput(t, s.r.Handler, "refused_clearance")
			}
			want := "requires one refusal mark"
			if kind == "mismatched" || kind == "reason" {
				want = "refusal mark does not match"
			}
			s.fail(t, in, want, func(_ *laterRun, x *StateResult) {
				if x.Err == nil || len(x.Decisions) != 1 {
					t.Fatal("missing real refusal mark")
				}
				switch kind {
				case "missing":
					x.Decisions = nil
				case "extra":
					x.Decisions = append(x.Decisions, x.Decisions[0])
				case "mismatched":
					x.Decisions[0].Source = "other"
				case "reason":
					replaceOrderPayload(t, &x.Decisions[0], event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: "other"})
				}
			}, nil)
		})
	}
}

func testRefusedCancel(t *testing.T) {
	t.Run("marks", func(t *testing.T) { testReportMarks(t, false) })
	t.Run("refused_cancel", func(t *testing.T) {
		s := beginReports(t, paperBuy)
		s.check(t, s.mark(t), s.badCancel(t, "bad"))
	})
	t.Run("as_next_input", func(t *testing.T) {
		s := beginReports(t, paperBuy)
		s.check(t, s.badCancel(t, "bad"))
	})
	t.Run("resume", func(t *testing.T) {
		prefix := beginReports(t, paperBuy)
		prefix.apply(t, prefix.badCancel(t, "bad"))
		for _, kind := range []string{"cancel", "retire", "clear"} {
			t.Run(kind, func(t *testing.T) {
				s := beginReports(t, paperBuy)
				s.apply(t, s.badCancel(t, "bad"))
				resumed := prefix.resume(t)
				cid := s.order.ClientOrderID
				in := venueInput(t, s.r, s.order, "true", "canceled", "A", reportAt)
				step := appliedStep(in, cid, firstAck(in, "canceled"))
				switch kind {
				case "retire":
					step = s.retire(t)
				case "clear":
					step = clearedStep(clearanceInput(t, s.r, s.order), cid)
				}
				s.apply(t, step)
				resumed.apply(t, step)
				if !bytes.Equal(s.r.log.Bytes(), resumed.r.log.Bytes()) {
					t.Fatal("continuation diverged")
				}
				resumed.check(t)
			})
		}
	})
}

func testNamedSell(t *testing.T) {
	t.Run("named_sell_retire_refused", func(t *testing.T) {
		s := beginReports(t, paperSell)
		s.check(t, s.badCancel(t, "bad"), s.retire(t))
	})
	t.Run("resume", func(t *testing.T) {
		s := beginReports(t, paperSell)
		s.apply(t, s.badCancel(t, "bad"))
		s.apply(t, s.retire(t))
		s.check(t)
	})
}

// The handler can lose facts that the writer still holds. Isolate each
// disqualifying fact while the handler sees an undecided order, then
// exercise the recorder with damaged verdicts (ADR 0026 point 2, ADR 0030 §2).
func TestBoostClearanceHistory(t *testing.T) {
	const want = "ineligible for Boost clearance"
	for _, kind := range []string{"ended", "synthetic", "acknowledged", "venue", "accepted", "unsent", "dry"} {
		t.Run(kind, func(t *testing.T) {
			s := beginReports(t, paperBuy)
			r, o := s.r, s.order
			e := boostOrder{release: r.released[o.ClientOrderID], state: o}
			switch kind {
			case "ended":
				e.state.End = &event.StateOrderEnd{CauseID: "earlier", Status: "canceled", EndedAt: refusalAt}
			case "synthetic":
				e.state.SyntheticEndID = new("synthetic-lifecycle:" + o.ClientOrderID)
			case "acknowledged":
				e.state.FirstAcknowledgement = &event.StateAcknowledgement{InputID: "earlier", At: refusalAt}
			case "venue":
				e.state.VenueID = new("A")
			case "accepted":
				e.accepted = true
			case "unsent":
				e.release.Send = false
			case "dry":
				e.release.Mode = event.TradingModeDryRun
			}
			l := boostOrders{h: r.Handler, entries: []boostOrder{e}}
			in := clearanceInput(t, r, o)
			ev := &acceptance{}
			d, err := r.Handler.Apply(context.WithValue(t.Context(), acceptanceKey{}, ev), in)
			if err != nil || len(d) != 0 || !ev.proves(r.Handler, in) {
				t.Fatalf("expected an applied clearance, got %v %v", d, err)
			}
			report, _, err := l.readReport(StateResult{Input: in, Decisions: d, evidence: ev})
			if err == nil || !strings.Contains(err.Error(), want) || report != nil || !reflect.DeepEqual(l.entries[0], e) || len(l.cleared) != 0 {
				t.Fatalf("clearance changed history or failed to stop: %+v %v", report, err)
			}
		})
	}
	for _, f := range []orderFixture{paperBuy, dryBuy} {
		t.Run(f.mode, func(t *testing.T) {
			s := beginReports(t, f)
			cid := s.order.ClientOrderID
			if f == paperBuy {
				v := venueInput(t, s.r, s.order, "first", "submitted", "A", reportAt)
				s.apply(t, appliedStep(v, cid, firstAck(v, "submitted")))
			}
			in := clearanceInput(t, s.r, s.order)
			in.Sequence = s.next
			for _, r := range []*laterRun{s.r, s.resume(t).r} {
				r.verdicts.undecided = []undecidedOrder{{id: cid}}
				failOrder(t, r, in, want, nil)
			}
		})
	}
}

func testOrderClearance(t *testing.T) {
	t.Run("marks", func(t *testing.T) {
		testReportMarks(t, true)
		t.Run("applied_decision", func(t *testing.T) {
			s := beginReports(t, paperBuy)
			s.fail(t, clearanceInput(t, s.r, s.order), "unexpected decisions", extraReportDecision, nil)
		})
	})
	t.Run("refused_no_release", func(t *testing.T) {
		s := laterStart{mode: event.TradingModePaper}
		r := s.start(t, nil)
		in := laterInput(t, r.Handler, "refused_clearance")
		in.Sequence = 3
		got, reason := r.commitBook(t, in)
		if !strings.Contains(reason, "not an order this run released") || len(got.Orders) != 0 || !reflect.DeepEqual(got.Report, refusedStep(in, reason, false).report) {
			t.Fatalf("%s: %+v", reason, got)
		}
		resumed := s.start(t, r.log.Bytes())
		mark := orderMark(t, r)
		mark.Sequence = 4
		for _, run := range []*laterRun{r, resumed} {
			if _, reason := run.commitBook(t, mark); reason != "" {
				t.Fatal(reason)
			}
		}
		if !bytes.Equal(r.log.Bytes(), resumed.log.Bytes()) {
			t.Fatal("divergence after refusal")
		}
	})
	for _, kind := range strings.Fields(`buy swap_as_of source event_time precision key_case not_counted sell sell/snapshot_accepted sell/snapshot_refused
 next_input after_submitted after_refused_cancel wrong_account wrong_decision duplicate mixed repeated contradicted after_end after_accept
 next_decision refused_first_successor resume/sell_snapshot resume/contradicted`) {
		t.Run(kind, func(t *testing.T) {
			f := paperBuy
			if strings.Contains(kind, "sell") {
				f = paperSell
			}
			s := beginReports(t, f)
			o, cid := s.order, s.order.ClientOrderID
			in := clearanceInput(t, s.r, o)
			settlement := clearedStep(in, cid)
			const ruled = "not an order this run released"
			switch kind {
			case "buy", "sell":
				s.check(t, s.mark(t), settlement)
			case "next_input":
				s.check(t, settlement)
			case "after_refused_cancel":
				s.check(t, s.badCancel(t, "bad"), settlement)
			case "swap_as_of":
				other := editReport(in, "123456789Z", "123456788Z")
				s.fail(t, in, "applied Boost input evidence disagrees", nil, &other)
			case "source":
				in.Source = s.r.cfg.Adapter
				s.fail(t, in, "operator", nil, nil)
			case "event_time":
				in.EventTime = in.EventTime.Add(time.Second)
				s.fail(t, in, "event time", nil, nil)
			case "precision":
				s.fail(t, editReport(in, "123456789Z", "1234567891Z"), "as_of", nil, nil)
			case "key_case":
				s.fail(t, editReport(in, "as_of", "As_Of"), "as_of", nil, nil)
			case "not_counted":
				s.fail(t, in, "not counted", uncountedReport, nil)
			case "sell/snapshot_accepted", "sell/snapshot_refused", "resume/sell_snapshot":
				s.apply(t, settlement)
				if kind == "resume/sell_snapshot" {
					s = s.resume(t)
				}
				if kind != "sell/snapshot_refused" {
					// A clearance frees nothing, so an accepted snapshot
					// restates the release quantity (ADR 0030 §2).
					in := orderReport(t, s.r, "snapshot_while_selling")
					in.Sequence = s.next
					got, reason := s.r.commitBook(t, in)
					want := []event.StateWorkingSell{{InstrumentID: "SPY", Quantity: new(int64(22)), ListingIDs: []string{},
						ClientOrderIDs: []string{cid}, SnapshotID: new(in.ID)}}
					if reason != "" || !reflect.DeepEqual(got.WorkingSells, want) {
						t.Fatalf("working sells %s: %+v", reason, got.WorkingSells)
					}
					break
				}
				s.fail(t, orderReport(t, s.r, "refused_snapshot_while_selling"), "cannot change a stated Boost sell reservation", func(_ *laterRun, x *StateResult) {
					if x.Err == nil {
						t.Fatal("expected handler refusal")
					}
				}, nil)
			case "after_submitted", "after_end", "after_accept":
				status, reason := "submitted", "venue has already named"
				if kind == "after_end" {
					status, reason = "canceled", ruled
				}
				if kind == "after_accept" {
					status, reason = "cancel-pending", ruled
					s.working = true
				}
				v := venueInput(t, s.r, o, "first", status, "A", reportAt)
				s.check(t, appliedStep(v, cid, firstAck(v, status)), refusedStep(in, reason, false))
			case "wrong_account", "wrong_decision", "duplicate", "mixed", "refused_first_successor":
				var p event.RebalanceClearedPayload
				if err := json.Unmarshal(in.Payload, &p); err != nil {
					t.Fatal(err)
				}
				reason := "is for account"
				switch kind {
				case "wrong_account", "refused_first_successor":
					p.AccountID = "other"
				case "wrong_decision":
					p.DecisionID, reason = "wrong", "which decision wrong did not release"
				case "duplicate":
					p.ClientOrderIDs, reason = []string{cid, cid}, "strictly ascending"
				case "mixed":
					p.ClientOrderIDs, reason = []string{cid, "zz-unknown"}, ruled
				}
				replaceOrderPayload(t, &in, p)
				if kind != "refused_first_successor" {
					s.apply(t, s.mark(t))
				}
				s.check(t, refusedStep(in, reason, false))
			case "repeated":
				in.ID = "again"
				s.check(t, settlement, refusedStep(in, ruled, false))
			case "contradicted", "resume/contradicted":
				v := venueInput(t, s.r, o, "late", "canceled", "A", reportAt)
				s.check(t, settlement, refusedStep(v, "owner cleared as never sent", false, cid))
			case "next_decision":
				s.apply(t, settlement)
				s.failNextClose(t, "cleared", clearanceHistoryStop)
			default:
				t.Fatal(kind)
			}
		})
	}
}

func TestBoostOrdersClearedSellGuard(t *testing.T) {
	r := paperSell.committed(t)
	o := paperSell.want(r)
	clearedStep(clearanceInput(t, r, o), o.ClientOrderID).change(&o)
	l := boostOrders{h: r.Handler, mark: r.mark, markAt: r.markAt, entries: []boostOrder{{release: r.released[o.ClientOrderID], state: o}}}
	// With no stated basis, even an accepted snapshot stops for a person
	// (ADR 0030 §2); a refused one keeps the reservation refusal.
	for cause, want := range map[error]string{nil: "stops for a person", fmt.Errorf("refused snapshot"): "cannot change a stated Boost sell reservation"} {
		x := StateResult{Input: paperSell.snapshot(t, r), Err: cause}
		if err := l.write(x, boostStateFrame{}, &event.AccountStatePayload{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("snapshot: %v", err)
		}
	}
}

func testReportNaming(t *testing.T) {
	t.Run("never_later", testNamingBeforeRelease)
	t.Run("releases/zero", func(t *testing.T) {
		r := paperBuy.start(t)
		basis, err := readBoostBasis(paperBuy.snapshot(t, r))
		if err != nil {
			t.Fatal(err)
		}
		l := boostOrders{h: r.Handler, mark: r.mark, markAt: r.markAt, snapshot: &basis}
		in := laterInput(t, r.Handler, "refused_lifecycle")
		ev := &acceptance{}
		d, cause := r.Handler.Apply(context.WithValue(t.Context(), acceptanceKey{}, ev), in)
		var p event.AccountStatePayload
		if err := l.write(StateResult{Input: in, Decisions: d, Err: cause, evidence: ev}, boostStateFrame{}, &p); err != nil || !reflect.DeepEqual(p.Report, refusedStep(in, "", true).report) || len(p.Orders) != 0 {
			t.Fatalf("zero releases: %+v %v", p.Report, err)
		}
	})
	for _, kind := range []string{"two_releases_lexical", "releases/two"} {
		t.Run(kind, func(t *testing.T) { testReportPair(t, kind) })
	}
	for _, kind := range strings.Fields(`unknown unreadable/number unreadable/null unreadable/array unreadable/blank unreadable/short unreadable/space unreadable/absent unreadable/object_array unreadable/object_null specific input_order releases/one resume`) {
		t.Run(kind, func(t *testing.T) {
			s := beginReports(t, paperBuy)
			cid := s.order.ClientOrderID
			bad := s.badCancel(t, "z")
			switch kind {
			case "input_order", "resume":
				s.check(t, bad, s.badCancel(t, "a"))
			case "specific", "releases/one":
				s.check(t, bad)
			default:
				token := map[string]string{"unknown": `"tw-unknown"`, "unreadable/number": "7", "unreadable/null": "null", "unreadable/array": "[]", "unreadable/blank": `" "`, "unreadable/short": `"tw-"`, "unreadable/space": `"` + cid + ` "`}[kind]
				in := bad.in
				switch kind {
				case "unreadable/absent":
					in.Payload = []byte("{}")
				case "unreadable/object_array":
					in.Payload = []byte("[]")
				case "unreadable/object_null":
					in.Payload = []byte("null")
				default:
					in = editReport(in, `"`+cid+`"`, token)
				}
				in.PayloadHash = event.HashPayload(in.Payload)
				s.check(t, refusedStep(in, "targetweight", true, cid))
			}
		})
	}
}

// The stream cannot yet state a second release. Seed an older buy before
// the real watched buy and use the real handler for every incoming report
// (ADR 0026 point 2, ADR 0030 §2).
func testReportPair(t *testing.T, kind string) {
	s := beginReports(t, paperBuy)
	r := s.r
	basis, err := readBoostBasis(paperBuy.snapshot(t, r))
	if err != nil {
		t.Fatal(err)
	}
	current := s.order
	current.Delivery, current.ReleasingInputID = "released", new("delivered")
	old := current
	old.ClientOrderID = "tw-z"
	old.ReleaseDecisionID = "risk-order-released:tw-z"
	prior := r.released[current.ClientOrderID]
	prior.ClientOrderID = old.ClientOrderID
	r.release(prior)
	first := undecidedOrder{id: old.ClientOrderID}
	if strings.HasPrefix(kind, "venue_") {
		old.FirstAcknowledgement = &event.StateAcknowledgement{InputID: "earlier", At: refusalAt}
		old.VenueID = new("B")
		r.name(old.ClientOrderID)
		first.venueID = "B"
	}
	if kind == "venue_historical_reuse" {
		old.End = &event.StateOrderEnd{CauseID: "earlier", Status: "canceled", EndedAt: refusalAt}
	} else {
		r.verdicts.undecided = slices.Insert(r.verdicts.undecided, 0, first)
	}
	l := boostOrders{h: r.Handler, mark: r.mark, markAt: r.markAt, snapshot: &basis, entries: []boostOrder{
		{release: prior, state: old}, {release: r.released[current.ClientOrderID], state: current},
	}, strategy: committedBuyStrategy}
	in := venueInput(t, r, current, "report", "canceled", "B", reportAt)
	var want reportStep
	switch kind {
	case "venue_historical_reuse":
		want = appliedStep(in, current.ClientOrderID, nil)
		current.FirstAcknowledgement = &event.StateAcknowledgement{InputID: in.ID, At: reportAt}
		current.End = &event.StateOrderEnd{CauseID: in.ID, Status: "canceled", EndedAt: reportAt}
		current.VenueID = new("B")
	case "venue_tracked_collision":
		want = refusedStep(in, "already carries", false, current.ClientOrderID)
	case "two_releases_lexical":
		in = editReport(in, current.ClientOrderID, "unknown")
		want = refusedStep(in, "did not release", true, current.ClientOrderID, old.ClientOrderID)
	case "releases/two":
		in = s.badCancel(t, "report").in
		want = refusedStep(in, "was released as", false, current.ClientOrderID)
	}
	ev := &acceptance{}
	d, cause := r.Handler.Apply(context.WithValue(t.Context(), acceptanceKey{}, ev), in)
	if (cause == nil) != (want.refusal == "") || cause != nil && !strings.Contains(cause.Error(), want.refusal) {
		t.Fatalf("handler: %v", cause)
	}
	var p event.AccountStatePayload
	if err := l.write(StateResult{Input: in, Decisions: d, Err: cause, evidence: ev}, boostStateFrame{}, &p); err != nil {
		t.Fatal(err)
	}
	if want.change != nil {
		want.change(&current)
	}
	orders := []event.StateOrder{current}
	if want.report.AllEarlierReleases {
		want.change(&old)
		orders = append(orders, old)
	}
	if !reflect.DeepEqual(p.Report, want.report) || !reflect.DeepEqual(p.Orders, orders) || !reflect.DeepEqual(l.entries[0].state, old) || !reflect.DeepEqual(l.entries[1].state, current) {
		t.Fatalf("wrong report or order history: %+v %+v", p.Report, p.Orders)
	}
}

func testNamingBeforeRelease(t *testing.T) {
	r := paperBuy.start(t)
	in := laterInput(t, r.Handler, "refused_lifecycle")
	in.Sequence = 6
	p, reason := r.commitBook(t, in)
	if reason == "" || !reflect.DeepEqual(p.Report, refusedStep(in, reason, true).report) {
		t.Fatalf("early report: %+v", p.Report)
	}
	resumed := paperBuy.resume(t, r.log.Bytes())
	for _, run := range []*laterRun{r, resumed} {
		closeIn := orderClose(t, run)
		closeIn.Sequence = 7
		got, reason := run.commitBook(t, closeIn)
		if reason != "" || !reflect.DeepEqual(got.Orders, []event.StateOrder{paperBuy.want(run)}) || len(run.named) != 0 {
			t.Fatalf("later release named: %s %+v", reason, got.Orders)
		}
	}
	if !bytes.Equal(r.log.Bytes(), resumed.log.Bytes()) {
		t.Fatal("later release diverged")
	}
	paperBuy.resume(t, r.log.Bytes())
}

func testReportInterleaved(t *testing.T) {
	a, b := beginReports(t, paperBuy), beginReports(t, paperSell)
	soloA, soloB := beginReports(t, paperBuy), beginReports(t, paperSell)
	in := venueInput(t, a.r, a.order, "report", "canceled", "A", reportAt)
	cancel := appliedStep(in, a.order.ClientOrderID, firstAck(in, "canceled"))
	settlement := clearedStep(clearanceInput(t, b.r, b.order), b.order.ClientOrderID)
	a.apply(t, cancel)
	b.apply(t, settlement)
	a.apply(t, a.mark(t))
	b.apply(t, b.mark(t))
	soloA.apply(t, cancel)
	soloA.apply(t, soloA.mark(t))
	soloB.apply(t, settlement)
	soloB.apply(t, soloB.mark(t))
	if !bytes.Equal(a.r.log.Bytes(), soloA.r.log.Bytes()) || !bytes.Equal(b.r.log.Bytes(), soloB.r.log.Bytes()) {
		t.Fatal("interleaved reports diverged")
	}
}

// A bar alone leaves the snapshot stale. Staged history must stop the
// decision before routing, even when the target also states it (ADR 0030 §2).
func (s reportRun) failNextClose(t *testing.T, history, want string) {
	t.Helper()
	s.apply(t, reportStep{in: laterInput(t, s.r.Handler, "bar")})
	s.fail(t, reportClose(t, s.r), want, func(_ *laterRun, x *StateResult) {
		var p event.TargetsDecidedPayload
		if x.Err != nil || len(x.Decisions) != 1 || json.Unmarshal(x.Decisions[0].Payload, &p) != nil || p.WithheldReason != event.WithheldStaleAccountSnapshot {
			t.Fatal("expected a single stale-snapshot target")
		}
		if err := checkBoostTargetHistory(p.Boost); err == nil || !strings.Contains(err.Error(), "the Boost target lists "+history+" orders") {
			t.Fatalf("expected %s history, got %v", history, err)
		}
	}, nil)
}

// Give the strategy the valid version and the writer a different one.
// A nil handler error cannot validate unstated orders or payloads (ADR 0030 §1).
func TestBoostReportProvenance(t *testing.T) {
	for _, kind := range []string{"status_schema", "clearance_schema", "clearance_unknown", "status_unknown", "quantity", "not_object"} {
		t.Run(kind, func(t *testing.T) {
			s := beginReports(t, paperBuy)
			handed := venueInput(t, s.r, s.order, "report", "canceled", "A", reportAt)
			if strings.HasPrefix(kind, "clearance") {
				handed = clearanceInput(t, s.r, s.order)
			}
			in := handed
			want := "schema version"
			switch kind {
			case "status_schema", "clearance_schema":
				in.SchemaVersion++
			case "clearance_unknown", "status_unknown":
				in = editReport(in, s.order.ClientOrderID, "tw-unknown")
				want = "stated release"
				if kind == "clearance_unknown" {
					want = "stated uncleared order"
				}
			case "quantity":
				in = s.badCancel(t, "report").in
				want = "does not describe a stated release"
			case "not_object":
				in.Payload = []byte("[]")
				in.PayloadHash = event.HashPayload(in.Payload)
				want = "cannot unmarshal array"
			}
			s.fail(t, in, want, nil, &handed)
		})
	}
	t.Run("missing_context", func(t *testing.T) {
		s := beginReports(t, paperBuy)
		in := venueInput(t, s.r, s.order, "report", "submitted", "A", reportAt)
		var absent context.Context
		out, err := s.r.Handler.Apply(absent, in)
		if err != nil || len(out) != 0 {
			t.Fatalf("context changed application: %v %v", out, err)
		}
		in.Sequence = 7
		if _, err := s.r.writer.build(StateResult{Input: in}); err == nil || !strings.Contains(err.Error(), "applied Boost input evidence disagrees") {
			t.Fatalf("unproven acknowledgement: %v", err)
		}
	})
	t.Run("nonvenue", func(t *testing.T) {
		l := boostOrders{}
		if err := l.nameRefused(event.Envelope{Type: event.RebalanceClearedEventType}, &event.StateReport{}); err == nil || !strings.Contains(err.Error(), "expected a refused Boost venue report") {
			t.Fatalf("nonvenue: %v", err)
		}
	})
	t.Run("inconsistent_membership", func(t *testing.T) {
		s := beginReports(t, paperBuy)
		o := s.order
		entry := boostOrder{release: s.r.released[o.ClientOrderID], state: o}
		l := boostOrders{entries: []boostOrder{entry, entry}}
		if err := l.nameRefused(s.badCancel(t, "bad").in, &event.StateReport{}); err == nil || !strings.Contains(err.Error(), "names disagree") {
			t.Fatalf("duplicate released ID: %v", err)
		}
	})
}
