package report_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// saleRun is a Boost run of the real handler, recorded to the durable log a
// live engine leaves, the inputs it refused included. Every reading of the
// log starts from its bytes, as a restarted reporter does.
type saleRun struct {
	t        *testing.T
	recorder *journal.Recorder
	log      *syncBuffer
	hash     string
	sequence uint64
}

const saleRunVersion = "boost/1.0.0+test"

// saleAccount is a synthetic paper account.
const saleAccount = "DUBOOST"

func newSaleRun(t *testing.T, mode string) *saleRun {
	t.Helper()
	cfg := boostConfigurationIn(t, mode)
	cfg.AccountID = saleAccount
	handler, err := targetweight.New(saleRunVersion, cfg, targetweight.Options{DecideFrom: day(0)})
	if err != nil {
		t.Fatal(err)
	}
	r := &saleRun{t: t, log: &syncBuffer{}, hash: event.TargetWeightConfigurationHash(cfg)}
	log, err := journal.CreateLog(r.log, journal.NewLogHeader(r.hash, saleRunVersion))
	if err != nil {
		t.Fatal(err)
	}
	r.recorder = journal.NewDurableRecorder(handler, log, journal.DefaultMaxRecords)
	if _, err := r.apply("configuration", event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), day(0), cfg); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *saleRun) apply(id, eventType string, version uint32, at time.Time, payload any) ([]event.Envelope, error) {
	r.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		r.t.Fatal(err)
	}
	r.sequence++
	return r.recorder.Apply(context.Background(), event.Envelope{ID: id, Type: eventType, SchemaVersion: version,
		EnvelopeVersion: event.CurrentEnvelopeVersion, EventTime: at, RecordedAt: at, Sequence: r.sequence, Source: "test",
		StrategyVersion: saleRunVersion, ConfigurationHash: r.hash, PayloadHash: event.HashPayload(raw), Payload: raw})
}

// reading feeds the run IBKR's full reading at minute n: 60 SPY at 100 with
// 2,000 borrowed, its Excess Liquidity cushion of net liquidation, and open as
// the orders it lists, and returns the sales back to 98% released from it. The first keeps 40 and sells 20.
func (r *saleRun) reading(n int, cushion float64, open ...event.BrokerOrder) []event.OrderReleasedPayload {
	r.t.Helper()
	b := event.BrokerSnapshotPayload{AccountID: saleAccount, AsOf: saleMinute(n), MarketOpen: true, NetLiquidation: 4000, ExcessLiquidity: cushion * 4000,
		Positions: []event.BrokerPosition{{InstrumentID: "SPY", Quantity: 60, Mark: 100, MarkSet: true}}, OpenOrders: append([]event.BrokerOrder{}, open...)}
	out, err := r.apply(fmt.Sprintf("broker:%d", n), event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, b.AsOf, b)
	if err != nil {
		r.t.Fatal(err)
	}
	var sales []event.OrderReleasedPayload
	for _, e := range out {
		if e.Type == event.OrderReleasedEventType {
			var p event.OrderReleasedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				r.t.Fatal(err)
			}
			sales = append(sales, p)
		}
	}
	return sales
}

// sale is the sale of 20 an urgent margin alarm fires at minute n.
func (r *saleRun) sale(n int) event.OrderReleasedPayload {
	r.t.Helper()
	sales := r.reading(n, 0.1)
	if len(sales) != 1 || sales[0].Quantity != 20 {
		r.t.Fatalf("setup: released %+v, want one sale of 20", sales)
	}
	return sales[0]
}

// fill feeds execution p as input id and checks that the engine refuses it
// for reason, or reads it when reason is empty.
func (r *saleRun) fill(id string, p event.TargetWeightFillPayload, reason string) {
	r.t.Helper()
	_, err := r.apply(id, event.FillEventType, p.SchemaVersion(), p.FilledAt, p)
	if (reason == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), reason) {
		r.t.Fatalf("setup: the engine read fill %s as %v, want the refusal %q (none when empty)", id, err, reason)
	}
}

// retire feeds the adapter's retirement of sale o as never sent.
func (r *saleRun) retire(o event.OrderReleasedPayload) error {
	p := event.OrderRetiredPayload{AccountID: saleAccount, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity,
		LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: saleMinute(30)}
	_, err := r.apply("retired", event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, p.RetiredAt, p)
	return err
}

// status feeds IBKR's report of sale o's status at minute n.
func (r *saleRun) status(n int, o event.OrderReleasedPayload, status string) error {
	_, err := r.apply("status:"+status, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, saleMinute(n),
		event.LimitOrderLifecyclePayload{AccountID: saleAccount, ClientOrderID: o.ClientOrderID, OrderID: "ib-1", InstrumentID: o.InstrumentID, Side: o.Side,
			Status: status, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: saleMinute(n), Message: status})
	return err
}

// cancel feeds IBKR's report that sale o is canceled; the engine refuses it
// on an order never sent.
func (r *saleRun) cancel(o event.OrderReleasedPayload) {
	_ = r.status(50, o, event.OrderLifecycleStatusCanceled)
}

// alerts checks both paths where the engine accepts the cancellation.
// Only the journal knows which matching cancellations the engine refused.
func (r *saleRun) alerts() (alerts, unread []report.Alert) {
	r.t.Helper()
	envelopes, _ := r.readAlerts(false)
	alerts, unread = r.readAlerts(true)
	compareSaleAlerts(r.t, envelopes, alerts)
	return alerts, unread
}

func (r *saleRun) readAlerts(fromJournal bool) (alerts, unread []report.Alert) {
	r.t.Helper()
	_, entries, err := report.LoadEntries(r.log.Bytes())
	if err != nil {
		r.t.Fatal(err)
	}
	if fromJournal {
		alerts, _, err = report.JournalAlerts(envelopesOf(entries), entries, "boost")
		if err != nil {
			r.t.Fatal(err)
		}
		return alerts, ofKind(alerts, report.KindVenueReportUnread)
	}
	if alerts, err = report.Alerts(envelopesOf(entries), "boost"); err != nil {
		r.t.Fatal(err)
	}
	_, reports, err := report.OrderLifecycles(entries, event.TargetWeightStrategyBoost)
	if err != nil {
		r.t.Fatal(err)
	}
	return alerts, report.UnreadReportAlerts(saleAccount, reports)
}

// saleMinute is minute n of the synthetic session the sales trade in.
func saleMinute(n int) time.Time { return day(1).Add(time.Duration(n-120) * time.Minute) }

// executed is execution id of shares of o.
func executed(o event.OrderReleasedPayload, id string, shares int64) event.TargetWeightFillPayload {
	return event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: id, InstrumentID: o.InstrumentID,
		Side: o.Side, Quantity: shares, Price: 96, Commission: 1, FilledAt: saleMinute(40)}
}

// TestAFillTheEngineRefusesCountsNothingTowardTheSale: a fill of the sale back
// to 98% that the Boost engine refuses adds nothing to what the sale has
// filled: it sends no routine fill message, raises the unread-report page
// once, and leaves the sale unfilled, so IBKR's cancel after it still pages
// the sale as failed with the log's unfilled count if the engine accepts
// the cancel. A refused cancel pages as unread too. The refusals are the
// real handler's (ADR 0019, "Alerting"; ADR 0026, point 2, "Boost";
// docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestAFillTheEngineRefusesCountsNothingTowardTheSale(t *testing.T) {
	// refused feeds whole, or whole changed by mutate, as the refused input.
	refused := func(mutate func(*event.TargetWeightFillPayload), reason string) func(*saleRun, event.OrderReleasedPayload) {
		return func(r *saleRun, o event.OrderReleasedPayload) {
			p := executed(o, "f1", o.Quantity)
			mutate(&p)
			r.fill("refused", p, reason)
		}
	}
	for name, c := range map[string]struct {
		mode   string
		feed   func(*saleRun, event.OrderReleasedPayload)
		fills  int    // routine fill messages for the sale, its accepted fills
		filled string // what the failed page says filled
	}{
		"of the wrong side":      {event.TradingModePaper, refused(func(p *event.TargetWeightFillPayload) { p.Side = event.OrderSideBuy }, "report describes buy SPY"), 0, "0 of 20"},
		"of another instrument":  {event.TradingModePaper, refused(func(p *event.TargetWeightFillPayload) { p.InstrumentID = "QQQ" }, "QQQ"), 0, "0 of 20"},
		"for another account":    {event.TradingModePaper, refused(func(p *event.TargetWeightFillPayload) { p.AccountID = "ira" }, "ira"), 0, "0 of 20"},
		"in fractional units":    {event.TradingModePaper, refused(func(p *event.TargetWeightFillPayload) { p.QuantityScale = 10000 }, "schema version 6"), 0, "0 of 20"},
		"past the sale's shares": {event.TradingModePaper, refused(func(p *event.TargetWeightFillPayload) { p.Quantity = 21 }, "past its 20 shares"), 0, "0 of 20"},
		"past the shares left": {event.TradingModePaper, func(r *saleRun, o event.OrderReleasedPayload) {
			r.fill("part", executed(o, "f1", 5), "")
			r.fill("refused", executed(o, "f2", 16), "past its 20 shares")
		}, 1, "5 of 20"},
		"under this sale's fill number": {event.TradingModePaper, func(r *saleRun, o event.OrderReleasedPayload) {
			r.fill("part", executed(o, "f1", 5), "")
			r.fill("refused", executed(o, "f1", 15), "reused")
		}, 1, "5 of 20"},
		"once, its number then used by a fill the engine reads": {event.TradingModePaper, func(r *saleRun, o event.OrderReleasedPayload) {
			r.fill("refused", executed(o, "f1", 21), "past its 20 shares")
			r.fill("part", executed(o, "f1", 5), "")
		}, 1, "5 of 20"},
		"on a sale retired as never sent": {event.TradingModePaper, func(r *saleRun, o event.OrderReleasedPayload) {
			if err := r.retire(o); err != nil {
				r.t.Fatalf("setup: the retirement was refused: %v", err)
			}
			r.fill("refused", executed(o, "f1", 20), "retired")
		}, 0, "0 of 20"},
		"on a sale a dry-run never sent": {event.TradingModeDryRun, refused(func(*event.TargetWeightFillPayload) {}, "dry-run"), 0, "0 of 20"},
	} {
		for _, path := range []struct {
			name    string
			journal bool
		}{{"Alerts", false}, {"JournalAlerts", true}} {
			t.Run(name+"/"+path.name, func(t *testing.T) {
				r := newSaleRun(t, c.mode)
				o := r.sale(10)
				c.feed(r, o)
				alerts, unread := r.readAlerts(path.journal)
				if fills := ofKind(alerts, report.KindSaleFilled); len(fills) != c.fills {
					t.Errorf("fill messages %+v, want %d: the refused fill sends none", fills, c.fills)
				}
				if len(unread) != 1 || unread[0].Key != "venue-report-unread:refused@"+saleAccount || unread[0].Severity != report.Urgent {
					t.Errorf("unread-report pages %+v, want one for the refused fill", unread)
				}
				cancelErr := r.status(50, o, event.OrderLifecycleStatusCanceled)
				alerts, unread = r.readAlerts(path.journal)
				failed := ofKind(alerts, report.KindSaleFailed)
				// The engine refused this matching cancellation of an unsent
				// order (ADR 0026): the journal reads its verdict and raises
				// no failure. The envelope-only reader trusts no mark, so it
				// pages the cancellation with no firm figure (fail closed,
				// AGENTS.md).
				if cancelErr != nil {
					if path.journal && (len(failed) != 0 || len(unread) != 2) {
						t.Errorf("refused cancellation: failures %+v, unread %+v", failed, unread)
					}
					if !path.journal && (len(failed) != 1 || !strings.Contains(failed[0].Body, "cannot be reconciled")) {
						t.Errorf("refused cancellation, envelope reader: failures %+v, want one with no firm figure", failed)
					}
					return
				}
				if len(failed) != 1 || failed[0].Severity != report.Urgent || !strings.Contains(failed[0].Body, c.filled+" filled") {
					t.Errorf("sale-failed pages %+v, want one urgent page saying %s filled", failed, c.filled)
				}
				const check = "After confirming nothing is working, check IBKR's executions for this order. This count leaves out any fill the engine refused."
				for _, a := range failed {
					if at := strings.Index(a.Body, check); at < 0 || at > strings.Index(a.Body, "unfilled in the log") {
						t.Errorf("the page lacks the execution check or refused-fill warning before the log's unfilled count: %s", a.Body)
					}
				}
			})
		}
	}
}

// TestAFillNumberOfAnEarlierSaleCountsNothingTowardTheNext: fill numbers are
// the account's, not one order's, so the engine refuses a fill of a second
// sale under the first's, and it counts nothing toward either (ADR 0019,
// "Explained means").
func TestAFillNumberOfAnEarlierSaleCountsNothingTowardTheNext(t *testing.T) {
	r := newSaleRun(t, event.TradingModePaper)
	first := r.sale(10)
	r.fill("first", executed(first, "f1", 20), "")
	r.reading(50, 0.6) // the alarm clears, so the next urgent one is its own
	second := r.sale(60)
	r.fill("refused", executed(second, "f1", 20), "reused")
	r.cancel(second)
	alerts, unread := r.alerts()
	if fills := ofKind(alerts, report.KindSaleFilled); len(fills) != 1 || fills[0].Key != "sale-filled:first@"+saleAccount {
		t.Errorf("fill messages %+v, want the first sale's only", fills)
	}
	if len(unread) != 1 || unread[0].Key != "venue-report-unread:refused@"+saleAccount {
		t.Errorf("unread-report pages %+v, want one for the refused fill", unread)
	}
	// The page cannot know what else the report would have changed.
	for _, a := range unread {
		if strings.Contains(a.Body, "unaffected") {
			t.Errorf("unread-report page promises other alerts are unaffected: %s", a.Body)
		}
	}
	failed := ofKind(alerts, report.KindSaleFailed)
	if len(failed) != 1 || !strings.Contains(failed[0].Body, "0 of 20 filled") {
		t.Fatalf("sale-failed pages %+v, want the second sale's, nothing filled", failed)
	}
	checkUnreconciledSale(t, failed[0], "0 of 20 filled", "20 unfilled")
}

// TestAnAcceptedFillOfTheSaleCountsOnceAcrossAReporterRestart: each fill the
// engine reads counts once, a redelivery included, and a reporter that starts
// again reads the same alerts under the same keys, which is what keeps one
// from being sent twice. The engine refuses the owner's clearance of a sale
// (targetweight.BoostVerdicts.ClearNeverSent), so a fill after one counts.
func TestAnAcceptedFillOfTheSaleCountsOnceAcrossAReporterRestart(t *testing.T) {
	r := newSaleRun(t, event.TradingModePaper)
	o := r.sale(10)
	clearance := event.RebalanceClearedPayload{AccountID: saleAccount, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID},
		AsOf: saleMinute(20), Operator: "owner", Detail: "never sent"}
	if _, err := r.apply("cleared", event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, clearance.AsOf, clearance); err == nil {
		t.Fatal("setup: the engine applied a clearance of a sale back to 98%")
	}
	r.fill("part", executed(o, "f1", 5), "")
	alerts, _ := r.alerts()
	before := ofKind(alerts, report.KindSaleFilled)
	if len(before) != 1 || !strings.Contains(before[0].Body, "5 of 20 filled, 15 still to fill") {
		t.Fatalf("fill messages %+v, want the part fill's", before)
	}
	r.fill("part:again", executed(o, "f1", 5), "")
	r.fill("rest", executed(o, "f2", 15), "")
	r.cancel(o)
	alerts, _ = r.alerts()
	after := ofKind(alerts, report.KindSaleFilled)
	// The first notice keeps its key, and once the whole log is read states
	// no remainder the later fill overtook.
	if len(after) != 2 || after[0].Key != before[0].Key || !strings.Contains(after[0].Body, "5 of 20 filled, and later fills in the log complete the sale") ||
		!strings.Contains(after[1].Body, "20 of 20 filled, the sale is complete") {
		t.Errorf("fill messages after a restart %+v, want the first under its key and the rest's", after)
	}
	checkCompleteCancellation(t, alerts)
}

// TestAFillAfterARefusedRetirementCompletesTheSale: once IBKR has named the
// sale, by a status report or an open-order listing, the engine refuses its
// retirement as never sent (targetweight.RetirementVerdict), so a later fill
// counts. Read as retired, the sale would lose the fill and be paged as
// failed, telling the owner to sell again shares already sold (ADR 0026,
// point 2, "Boost", amended 2026-10-22).
func TestAFillAfterARefusedRetirementCompletesTheSale(t *testing.T) {
	for name, named := range map[string]func(*saleRun, event.OrderReleasedPayload){
		"reported submitted": func(r *saleRun, o event.OrderReleasedPayload) {
			if err := r.status(20, o, event.OrderLifecycleStatusSubmitted); err != nil {
				r.t.Fatal(err)
			}
		},
		"listed open": func(r *saleRun, o event.OrderReleasedPayload) {
			r.reading(20, 0.6, event.BrokerOrder{BrokerOrderID: "ib-1", ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
				Status: event.BrokerOrderWorking, RemainingQuantity: o.Quantity})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSaleRun(t, event.TradingModePaper)
			o := r.sale(10)
			named(r, o)
			if err := r.retire(o); err == nil {
				t.Fatal("setup: the engine read the retirement of a sale IBKR named")
			}
			r.fill("whole", executed(o, "f1", o.Quantity), "")
			r.cancel(o)
			alerts, _ := r.alerts()
			if fills := ofKind(alerts, report.KindSaleFilled); len(fills) != 1 || !strings.Contains(fills[0].Body, "20 of 20 filled, the sale is complete") {
				t.Errorf("fill messages %+v, want the whole fill's", fills)
			}
			checkCompleteCancellation(t, alerts)
		})
	}
}

// checkCompleteCancellation: a cancellation of a sale the log counts in full
// still pages, but reads complete and asks for no further sale
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func checkCompleteCancellation(t *testing.T, alerts []report.Alert) {
	t.Helper()
	failed := ofKind(alerts, report.KindSaleFailed)
	if len(failed) != 1 || !strings.Contains(failed[0].Title, "complete") || !strings.Contains(failed[0].Body, "Do not place another order") ||
		strings.Contains(failed[0].Body, "by hand") {
		t.Errorf("a sale filled in full: want one cancellation page reading complete, got %+v", failed)
	}
}
