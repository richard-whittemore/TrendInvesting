package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// OrderState is where a released order stands, as the log records it.
type OrderState string

// The three lifecycle states of a released order, in the order it passes
// through them (ADR 0027, section 4; ADR 0022).
const (
	// LifecycleCommitted: its risk.order.released is in a committed group, so it
	// is durable and possibly sent, and no later input shows the adapter
	// has it.
	LifecycleCommitted OrderState = "committed"
	// LifecycleReleased: a later input is committed. The adapter sends its next
	// input only once it holds the reply to its last, so it holds this
	// order.
	LifecycleReleased OrderState = "released"
	// LifecycleAcknowledged: the venue has reported on it, by a lifecycle report
	// or a fill naming its client order ID that the engine reads (see
	// OrderLifecycles).
	LifecycleAcknowledged OrderState = "acknowledged"
	// LifecycleRetired: the adapter, or the owner, retired it as never sent
	// (execution.order.retired) and the engine reads the retirement: no venue
	// received it, so none will ever acknowledge it (the owner's decision of
	// 2026-10-22).
	LifecycleRetired OrderState = "retired"
)

// Order is one released order and its lifecycle state.
type Order struct {
	ClientOrderID string
	AccountID     string
	InstrumentID  string
	Side          string
	Quantity      int64
	QuantityScale int64
	LimitPrice    float64
	Mode          string
	// Send is false for a dry-run release, which is never sent and so is
	// never acknowledged (ADR 0026, point 3, "Mode").
	Send  bool
	State OrderState
	// CommittedAt is the release decision's recorded time, which is its
	// input's.
	CommittedAt time.Time
	// AcknowledgedAt is when the venue's first report about it occurred, and
	// Acknowledgement that report's status ("fill" for an execution).
	AcknowledgedAt  time.Time
	Acknowledgement string
	// Retirement is a retired order's reason (event.OrderRetiredSessionOver
	// or event.OrderRetiredByOwnerReason), RetirementDetail what refused it
	// or why the owner retired it, RetiredBy who retired it and RetiredAt
	// when.
	Retirement       string
	RetirementDetail string
	RetiredBy        string
	RetiredAt        time.Time

	committedIn string // the input whose group holds its release
	retiredIn   string // the retirement input the engine read
	// cleared is set when a clearance the engine applies names the order
	// (ADR 0026, points 2 and 5). It leaves State, and so the reporter's
	// pages, as they are.
	cleared bool
	// venueReported is set when a venue's report in the log, a lifecycle
	// report or a fill, read or not, names the order, or names no order
	// readably and was recorded after the order's release. On a retired order it
	// proves the retirement's "never sent" wrong, so the retirement notice
	// must not say no venue received it (fail closed, AGENTS.md; the day's
	// summary reads the same evidence, Summary's markRetired).
	venueReported bool
	// The plain notice opens on retirement. The corrected one opens
	// once both retirement and the first report are in the log (docs/manual/alerts-and-dashboard.md,
	// "When an incident ends"). Later reports never move that opening.
	retirementNoticeAt int
	// venueReportUnpaged is set when one of those reports raised no page of
	// its own (one that can be read and names no order released before it),
	// so the retirement notice must not promise that the report is paged. A
	// Boost execution refused before raises none either, but its first copy
	// was paged, so it does not set it.
	venueReportUnpaged bool
}

// OrderLifecycles returns every released order in the log, in the order
// released, with its lifecycle state, and the venue's reports the engine did
// not read. entries are the log's committed records in recording order,
// inputs and decisions marked as such; strategyID is the run's
// configuration's (AccountOf). A release at a schema version this build does
// not read is refused (ADR 0015).
//
// The log commits an input the engine refused as well as one it read
// (journal.Recorder.Apply). From rules 1.43.0 it marks each report, retirement
// and clearance refused (journal.Refusals), and one so marked acknowledges,
// ends and clears nothing; a mark that is damaged refuses the log, as a
// release that does not read does. Every other is judged by the run's own rule
// for its orders, and only one that rule reads acknowledges an order. In a log
// of earlier rules, which marks none, that is the engine's reading but for one
// known limit: the engine also refuses a lifecycle report whose venue order ID
// another order already holds (ADR 0026, point 5, amended 2026-10-18). There
// such a report acknowledges its order and raises no alert, and in a momentum
// run a cancellation ends it (docs/manual/engine.md, "When two sells carry one
// IBKR order ID").
// A Boost run reads a lifecycle report (version 2) that describes the order
// as released (event.LimitOrderLifecyclePayload's Describes), but none on an
// order no venue can have received (neverSent). A momentum run reads
// lifecycle reports and fills (version 5) by event.OrderReports, the rule
// the engine applies before its risk gate's: one that does not describe the
// order, takes it past its quantity in total, reuses a fill id for another
// execution, or arrives once the order is terminal is refused. A lifecycle report or a fill, in
// either run, at a schema version the run does not read, or that does not
// validate, is returned as unread whatever order it names, and its client
// order ID may be unknown (empty): it is refused before the order it names
// is known. A report that is read and refused, by the rule above or by its
// mark, is returned as unread when it names a released order. Each unread
// report gets its own alert rather than refusing the log, since the log is
// append-only and would be refused on every later reading. A report that can be read and names no
// released order changes nothing and raises no alert: it is
// reconciliation's to explain (ADR 0019).
// The exception is a Boost dry-run: it sends no order, so its engine refuses
// every venue report, and each is returned as unread (ADR 0026, point 3,
// "Mode", amended 2026-10-22).
// In a momentum run the owner's clearance (operator.rebalance.cleared) is
// read by event.OrderReports too, so a report on an order it cleared is
// refused as on a terminal order. In a Boost run the
// clearance is judged by the Boost count's rule (boostRejections), and one
// the engine refuses, whether the reporter cannot read it or its rule refuses
// it as a whole, is returned as unread too, with its order IDs, and alerts as
// an operator clearance, not a venue report. Any other strategy reads no
// clearance (isBoost, isMomentum).
// The adapter's or the owner's retirement of an order never sent
// (execution.order.retired) makes it retired when the engine would read it
// (retire): in a Boost run by the Boost count's rule too, so the order also
// leaves the orders awaiting the venue's word there. A venue's report on it
// after is unread, as the engine refuses it, whether or not it describes the
// order as released: it shows the order was sent, and no unacknowledged-order
// alert would follow.
// A dry-run momentum run's synthetic report on an order it never sent, a
// decision, ends the order by the same rule and acknowledges nothing
// (endSynthetic). A fill in a Boost run is read as the Boost engine reads it,
// by the risk gate's fill rule (risklimit.CheckFill, which
// risklimit.Gate.ObserveFill applies), not by event.OrderReports: the rule
// accepts a fill its order's release describes whatever the lifecycle
// reports before it said. Even a late fill after a cancellation acknowledges
// the order (docs/manual/order-lifecycle.md, "What it does"). A fill that
// cannot be read is unread whatever order it names, as above. A fill the
// rule refuses, or the engine refuses before its rule reads it (neverSent), acknowledges
// nothing and is returned as unread when it names a released order, whatever
// that order's state, as in a momentum run; the order itself still alerts as
// unacknowledged when it is due. One refused execution is returned once
// however often the log holds it (docs/manual/order-lifecycle.md). A
// damaged refusal mark, or one the log cannot place in its own input's
// group (placementProblem), refuses the whole reading (ADR 0027; fail
// closed, AGENTS.md; docs/manual/alerts-and-dashboard.md).
func OrderLifecycles(entries []journal.Entry, strategyID string) ([]Order, []UnreadReport, error) {
	return orderLifecycles(entries, strategyID, nil)
}

// orderLifecycles also records verdicts on venue reports by entry position
// when accepted is supplied for sale alerts (ADR 0019, "Alerting"). Record
// even a repeated refusal that raises no new page. A missing verdict means
// unknown, and a mark the placement check cannot place leaves the orders
// unreadable with no verdict. A processing failure permits that input alone to pass the usual
// checks for paging (journal.Refusals, ADR 0027, note of 2026-12-17).
// The orders still fail to read and later reports remain undecided.
func orderLifecycles(entries []journal.Entry, strategyID string, accepted map[int]bool) ([]Order, []UnreadReport, error) {
	var orders []*Order
	var unread []UnreadReport
	byID := map[string]*Order{}
	reports := event.NewOrderReports()
	fills := newBoostFills()
	var group string               // the input whose group the current record belongs to
	var boost *boostRejections     // the Boost engine's count, to judge a clearance as it does
	var envelopes []event.Envelope // the log's records, kept for Boost's count alone
	if isBoost(strategyID) {
		envelopes = make([]event.Envelope, 0, len(entries))
		for _, entry := range entries {
			envelopes = append(envelopes, entry.Envelope)
		}
		account, _, _ := AccountOf(envelopes) // unknown: no clearance is judged by account
		boost = newBoostRejections(account, strategyID)
		boost.dryRun = dryRun(envelopes)
	}
	refusals := journal.Refusals(entries)
	// Refusals stops the reading at the group holding a damaged mark. A
	// mark the placement check cannot read or place, or a refusal record
	// filed as an input, leaves no verdict to trust, even where Refusals
	// accepts it, so the orders do not read and the reader warns rather
	// than leave a sale's outcome out (ADR 0027, note of 2026-12-17; fail
	// closed, AGENTS.md).
	if err := placementProblem(entries); err != nil {
		return nil, nil, fmt.Errorf("report: %w", err)
	}
	for i, entry := range entries {
		e := entry.Envelope
		var marked error // why the engine refused e, as the log marks it
		if refusal, ok := refusals[i]; refusal.Damaged != nil {
			if accepted != nil && errors.Is(refusal.Damaged, journal.ErrProcessingFailed) {
				if _, counted, _ := acknowledge(e, nil, strategyID, byID, reports, fills, boost); counted {
					accepted[i] = true
				}
			}
			return nil, nil, fmt.Errorf("report: %w", refusal.Damaged)
		} else if ok {
			marked = errors.New(refusal.Reason)
		}
		// An approval that does not read may carry Halted, so the orders do
		// not read either, wherever it sits, as every other reader refuses
		// the journal (docs/manual/alerts-and-dashboard.md).
		if e.Type == event.OperatorRunApprovedEventType {
			if _, err := readApproval(e); err != nil {
				return nil, nil, err
			}
		}
		switch {
		case boost == nil:
			// The second-record approval must fit its configuration and,
			// for an IRA, its run's acceptance, as Boost's count below
			// checks (appliedApproval); only that count keeps the log.
			if i == 1 && e.Type == event.OperatorRunApprovedEventType {
				log := make([]event.Envelope, 0, len(entries))
				for _, entry := range entries {
					log = append(log, entry.Envelope)
				}
				if _, err := appliedApproval(log, i); err != nil {
					return nil, nil, err
				}
			}
		case marked != nil && (e.Type == event.OrderLifecycleEventType || e.Type == event.FillEventType):
			boost.refusedReport(e)
		default:
			applied, err := appliedApproval(envelopes, i)
			if err != nil {
				return nil, nil, err
			}
			boost.observe(e, entry.Kind, applied)
		}
		if entry.Kind == journal.KindInput {
			group = e.ID
			for _, o := range orders {
				if o.State == LifecycleCommitted && o.committedIn != group {
					o.State = LifecycleReleased
				}
			}
			if e.Type == event.RebalanceClearedEventType {
				switch {
				case boost != nil:
					// The Boost engine refuses a clearance it cannot read
					// and one its rule refuses as a whole.
					if u := boost.judgeClearance(e, marked); u != nil {
						u.position = i
						unread = append(unread, *u)
					} else {
						markCleared(e, byID)
					}
				case isMomentum(strategyID):
					if marked == nil && applyClearance(e, reports) != "" {
						markCleared(e, byID)
					}
				}
				continue
			}
			if e.Type == event.OrderRetiredEventType {
				if marked == nil {
					retire(e, i, strategyID, byID, reports, boost)
				}
				continue
			}
			var about []*Order // the orders this venue's report may be about
			if e.Type == event.OrderLifecycleEventType || e.Type == event.FillEventType {
				id := reportNames(e)
				if o, released := byID[id]; released {
					about = []*Order{o}
				} else {
					// Naming no order, or one not released before it (the ID
					// may be damaged: cut short, a trailing space), it may be
					// about any order released before it, so none of those
					// retired can be said to have reached no venue (ADR 0026,
					// point 2, "Boost", clarified 2026-12-16;
					// event.VenueReportNames; fail closed, AGENTS.md;
					// docs/manual/order-lifecycle.md). An order released
					// after it cannot be its subject.
					about = orders
				}
			}
			for _, o := range about {
				if !o.venueReported && o.State == LifecycleRetired {
					o.retirementNoticeAt = i
				}
				o.venueReported = true
			}
			u, readReport, pagedBefore := acknowledge(e, marked, strategyID, byID, reports, fills, boost)
			if u == nil && !pagedBefore {
				for _, o := range about {
					o.venueReportUnpaged = true
				}
			}
			if accepted != nil && (e.Type == event.FillEventType || e.Type == event.OrderLifecycleEventType) {
				accepted[i] = readReport
			}
			if u != nil {
				// Refused, it still names its order, whose retirement the
				// momentum run then refuses; boost reads its own above.
				reports.Refused(e)
				u.position = i
				unread = append(unread, *u)
			}
			continue
		}
		if e.Type == event.OrderLifecycleEventType {
			if err := endSynthetic(e, reports); err != nil {
				return nil, nil, err
			}
			continue
		}
		if e.Type != event.OrderReleasedEventType {
			continue
		}
		var p event.OrderReleasedPayload
		if err := read(e, releasedVersions, &p); err != nil {
			return nil, nil, err
		}
		if _, seen := byID[p.ClientOrderID]; seen {
			continue
		}
		o := &Order{
			ClientOrderID: p.ClientOrderID, AccountID: p.AccountID, InstrumentID: p.InstrumentID, Side: p.Side,
			Quantity: p.Quantity, QuantityScale: p.QuantityScale, LimitPrice: p.LimitPrice, Mode: p.Mode, Send: p.Send,
			State: LifecycleCommitted, CommittedAt: e.RecordedAt, committedIn: group,
		}
		orders = append(orders, o)
		byID[p.ClientOrderID] = o
		reports.Release(p)
		fills.release(p)
		if boost != nil {
			boost.release(p)
		}
	}
	out := make([]Order, len(orders))
	for i, o := range orders {
		out[i] = *o
	}
	return out, unread, nil
}

// reportNames returns the client order ID a venue's report names, read
// loosely, as the day's summary reads it, so a report at a version not read,
// or that does not validate, still counts as the venue's word on its order;
// "" when its payload does not read as JSON or names no client order ID as
// a non-empty string, a report that may then be about any order. A payload
// whose top level states client_order_id twice, or in another case, is read
// as naming none: encoding/json matches a key without regard to case and
// keeps the last of a repeated key, so another copy could name an order the
// decoded one does not (fail closed, ADR 0015).
func reportNames(e event.Envelope) string {
	if !clientOrderIDStatedOnce(e.Payload) {
		return ""
	}
	var named struct {
		ClientOrderID string `json:"client_order_id"`
	}
	if json.Unmarshal(e.Payload, &named) != nil {
		return ""
	}
	return named.ClientOrderID
}

// clientOrderIDStatedOnce reports whether raw is a JSON object whose top
// level states client_order_id exactly once, spelt exactly, and no key that
// matches it in another case. Only the top-level object's keys are read;
// each value is skipped whole.
func clientOrderIDStatedOnce(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	stated := 0
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		key, _ := token.(string)
		if strings.EqualFold(key, "client_order_id") {
			if key != "client_order_id" {
				return false
			}
			stated++
		}
		var skipped json.RawMessage
		if decoder.Decode(&skipped) != nil {
			return false
		}
	}
	return stated == 1
}

// endSynthetic reads a dry-run engine's synthetic report on an order it
// released and never sent (event.LimitOrderLifecyclePayload's Synthetic) by
// the rule the engine applied, so the order ends here as it ended there. It
// acknowledges nothing and counts no fill: no venue made it. A synthetic
// report the engine could not have recorded refuses the log, as a release
// that does not read does.
func endSynthetic(e event.Envelope, reports *event.OrderReports) error {
	var p event.LimitOrderLifecyclePayload
	if err := read(e, syntheticVersions, &p); err != nil {
		return err
	}
	if _, err := reports.Lifecycle(p); err != nil {
		return fmt.Errorf("report: %s %q %w", e.Type, e.ID, err)
	}
	return nil
}

// UnreadReport is a venue's report, or the owner's clearance
// (operator.rebalance.cleared), the log holds that the engine did not read:
// InputID is the input, ClientOrderID the order a report names (empty when
// its payload is at a version not read or does not decode), Reason why it
// was not read, and At when it was recorded. For a clearance, OrderIDs are
// the orders it names, as far as its payload can be decoded, and Refused is
// true when it was read and the engine's rule refuses it as a whole, false
// when it could not be read at all.
type UnreadReport struct {
	position                             int // input position in the log for acknowledgement ordering
	InputID, Type, ClientOrderID, Reason string
	At                                   time.Time
	OrderIDs                             []string
	Refused                              bool
}

// clearanceTitle is the title of a clearance's alert.
func clearanceTitle(account string, u UnreadReport) string {
	if u.Refused {
		return fmt.Sprintf("%s: operator clearance %s refused", account, u.InputID)
	}
	return fmt.Sprintf("%s: operator clearance %s not read", account, u.InputID)
}

// orderList names a clearance's orders, or says they are unknown.
func orderList(ids []string) string {
	if len(ids) == 0 {
		return "not known"
	}
	return strings.Join(ids, ", ")
}

// UnreadReportAlerts returns an urgent alert for each venue report, and each
// operator clearance, the engine did not read, one incident per input however often the reporter
// runs (ADR 0019, "Alerting"). Such a report acknowledges nothing, so an
// order it names stays unacknowledged and alerts in its own right.
func UnreadReportAlerts(account string, unread []UnreadReport) []Alert {
	out := make([]Alert, 0, len(unread))
	for _, u := range unread {
		if u.Type == event.RebalanceClearedEventType {
			verdict := "not read"
			if u.Refused {
				verdict = "refused"
			}
			out = append(out, Alert{
				Key: "venue-report-unread:" + u.InputID + "@" + account, Kind: KindVenueReportUnread, Lifecycle: LifecycleAcknowledge, OpenedAt: u.position, Severity: Urgent, AccountID: account, At: u.At,
				Title: clearanceTitle(account, u),
				Body: fmt.Sprintf("The log holds your clearance %s (orders %s), recorded at %s, which the engine did not apply (%s): %s. It clears nothing, so each order it names still counts as awaiting the venue's word. Check which Boost orders were never sent before clearing them again. Other alerts may not reflect what this clearance would have changed.",
					u.InputID, orderList(u.OrderIDs), u.At.UTC().Format(time.RFC3339), verdict, u.Reason),
			})
			continue
		}
		out = append(out, Alert{
			Key: "venue-report-unread:" + u.InputID + "@" + account, Kind: KindVenueReportUnread, Lifecycle: LifecycleAcknowledge, OpenedAt: u.position, Severity: Urgent, AccountID: account, At: u.At,
			Title: fmt.Sprintf("%s: venue report %s not read", account, u.InputID),
			Body: fmt.Sprintf("The log holds the venue's report %s (%s, client order ID %q), recorded at %s, which the engine did not read: %s. It acknowledges nothing. Check IBKR for the order it names before acting on it. Other alerts may not reflect what this report would have changed.",
				u.InputID, u.Type, u.ClientOrderID, u.At.UTC().Format(time.RFC3339), u.Reason),
		})
	}
	return out
}

// acknowledge marks the order a venue's report names as acknowledged, the
// first report only, when the engine reads the report (see OrderLifecycles),
// and returns the unread incident, if any, whether the engine read the
// report, including reports after the first (ADR 0022), and whether it is a
// Boost execution refused before, whose first copy was paged as unread, so
// it raises no incident of its own but is no unpaged report. marked is why
// the engine refused it, as the log marks it (nil when it marks none): such a
// report changes no count, and is unread for the rule's own reason when the
// rule refuses it too. reports
// holds the run's releases for the momentum run's rule, fills a Boost run's
// for the gate's, and boost the orders the owner cleared there (nil in any
// other run).
func acknowledge(e event.Envelope, marked error, strategyID string, byID map[string]*Order, reports *event.OrderReports, fills *boostFills, boost *boostRejections) (*UnreadReport, bool, bool) {
	unread := func(clientID, reason string) (*UnreadReport, bool, bool) {
		return &UnreadReport{InputID: e.ID, Type: e.Type, ClientOrderID: clientID, Reason: reason, At: e.RecordedAt}, false, false
	}
	momentum := isMomentum(strategyID)
	var client, status string
	var at time.Time
	var refused error
	switch {
	case e.Type == event.OrderLifecycleEventType:
		var p event.LimitOrderLifecyclePayload
		if err := read(e, lifecycleVersions, &p); err != nil {
			return unread(p.ClientOrderID, err.Error())
		}
		client, status, at = p.ClientOrderID, p.Status, p.OccurredAt
		if momentum {
			if _, refused = reports.CheckLifecycle(p); refused == nil && marked == nil {
				_, refused = reports.Lifecycle(p)
			}
		} else if o, ok := byID[client]; !ok {
			if boost != nil && boost.dryRun {
				return unread(client, strayInDryRun(client).Error())
			}
			return nil, false, false // reconciliation's to explain (ADR 0019)
		} else if refused = o.neverSent(boost); refused == nil && !p.Describes(o.released()) {
			refused = fmt.Errorf("it reports %s %s %s %s at %v, which does not describe order %s as released (%s %s %s %s at %.2f)",
				p.AccountID, p.Side, event.FormatQuantity(p.Quantity, p.QuantityScale), p.InstrumentID, p.LimitPrice, o.ClientOrderID, o.AccountID, o.Side, event.FormatQuantity(o.Quantity, o.QuantityScale), o.InstrumentID, o.LimitPrice)
		}
	case e.Type == event.FillEventType && momentum:
		var p event.TargetWeightFillPayload
		if err := read(e, targetWeightFillVersions, &p); err != nil {
			return unread(p.ClientOrderID, err.Error())
		}
		client, status, at = p.ClientOrderID, "fill", p.FilledAt
		if _, _, refused = reports.CheckFill(p); refused == nil && marked == nil {
			_, _, refused = reports.Fill(p)
		}
	case e.Type == event.FillEventType:
		var p event.TargetWeightFillPayload
		if err := read(e, targetWeightFillVersions, &p); err != nil {
			// One that cannot be read is unread whatever order it names, as
			// in a momentum run: its client order ID may be unknown, and
			// its alert is keyed by its input's ID.
			return unread(p.ClientOrderID, err.Error())
		}
		client, status, at = p.ClientOrderID, "fill", p.FilledAt
		o, ok := byID[client]
		var unsent error
		switch {
		case ok:
			unsent = o.neverSent(boost)
		case boost != nil && boost.dryRun:
			unsent = strayInDryRun(client)
		default:
			return nil, false, false // reconciliation's to explain (ADR 0019)
		}
		if unsent == nil && marked != nil {
			if _, unsent = fills.check(p); unsent == nil {
				unsent = marked
			}
		}
		if err := fills.refusal(p, unsent); err != nil {
			// A fill the Boost engine refuses acknowledges nothing. The same
			// execution again is the incident already raised.
			if fills.refusedBefore(p) {
				return nil, false, true
			}
			return unread(client, err.Error())
		}
	default:
		return nil, false, false // not a venue report
	}
	if refused == nil {
		refused = marked
	}
	o, ok := byID[client]
	switch {
	case !ok || errors.Is(refused, event.ErrNotReleased):
		// Reconciliation's to explain (ADR 0019), so no alert; but the
		// momentum run refused it, and its ID may be a damaged one, so it may
		// name any order released (event.VenueReportNames).
		reports.Refused(e)
		return nil, false, false
	case refused != nil:
		return unread(client, refused.Error())
	}
	if o.State != LifecycleAcknowledged {
		o.State, o.AcknowledgedAt, o.Acknowledgement = LifecycleAcknowledged, at, status
	}
	return nil, true, false
}

// boostFills reads a Boost run's fills by the rule the Boost engine's gate
// applies (risklimit.CheckFill), so the reporter and the engine cannot
// disagree about which fill counts. The rule needs no limits, so no gate is
// built: it holds each released order as the rule reads it and the fills
// applied, by account and fill ID, as the gate does, and the executions
// refused, so each is one incident.
type boostFills struct {
	orders  map[string]*risklimit.FillOrder
	applied map[string]map[string]event.TargetWeightFillPayload
	refused []event.TargetWeightFillPayload
}

func newBoostFills() *boostFills {
	return &boostFills{orders: map[string]*risklimit.FillOrder{}, applied: map[string]map[string]event.TargetWeightFillPayload{}}
}

// release records a released order, as the engine's gate does. OrderLifecycles
// passes each client order ID's first release only, read and validated (a
// named order of positive shares), so every release is one the rule holds.
func (b *boostFills) release(p event.OrderReleasedPayload) {
	b.orders[p.ClientOrderID] = &risklimit.FillOrder{AccountID: p.AccountID, ClientOrderID: p.ClientOrderID,
		InstrumentID: p.InstrumentID, Side: p.Side, Quantity: p.Quantity, QuantityScale: p.QuantityScale}
}

// check returns the rule's refusal of fill p, or whether p is a redelivery of
// an execution already applied. It changes nothing.
func (b *boostFills) check(p event.TargetWeightFillPayload) (redelivery bool, err error) {
	o := b.orders[p.ClientOrderID]
	account := p.AccountID
	if o != nil {
		account = o.AccountID
	}
	return risklimit.CheckFill(p, account, o, b.applied[account])
}

// accept applies fill p when the rule accepts it, or is a redelivery of an
// execution already applied, and returns the rule's refusal otherwise.
func (b *boostFills) accept(p event.TargetWeightFillPayload) error {
	redelivery, err := b.check(p)
	if err != nil || redelivery {
		return err
	}
	o := b.orders[p.ClientOrderID]
	account := o.AccountID
	o.Reported += p.Quantity
	if b.applied[account] == nil {
		b.applied[account] = map[string]event.TargetWeightFillPayload{}
	}
	b.applied[account][p.FillID] = p
	return nil
}

// holds reports whether execution p is one the rule applied, now or before.
func (b *boostFills) holds(p event.TargetWeightFillPayload) bool {
	seen, ok := b.applied[p.AccountID][p.FillID]
	return ok && seen.SameExecution(p)
}

// refusal applies fill p as the Boost engine does, and returns why the
// engine refuses it, or nil. unsent is neverSent's refusal for the order p
// names: the engine refuses such a fill before its gate's rule reads it,
// whatever the fill says, so it uses up no quantity and no fill ID.
func (b *boostFills) refusal(p event.TargetWeightFillPayload, unsent error) error {
	if unsent != nil {
		return unsent
	}
	return b.accept(p)
}

// neverSent returns why the Boost engine refuses every venue report, a
// status report or a fill, on order id, or nil when it reads them: no venue
// can have received an order a dry-run released (mode), one the owner
// cleared as never sent, or one retired as never sent, whatever the report
// says of it (ADR 0026, point 2, "Boost", amended 2026-10-18 and 2026-10-22;
// point 3, "Mode").
func neverSent(id, mode string, cleared, retired bool) error {
	switch {
	case mode == event.TradingModeDryRun:
		return fmt.Errorf("it reports on order %s, which this dry-run released and never sent", id)
	case cleared:
		return fmt.Errorf("it reports on order %s, which the owner cleared as never sent", id)
	case retired:
		return fmt.Errorf("it reports on order %s, which is terminal: it was retired as never sent", id)
	}
	return nil
}

// strayInDryRun is the Boost engine's refusal, in a dry-run, of a venue
// report on order id, which the run never released: a dry-run sends no
// order, so no venue can report on one (ADR 0026, point 3, "Mode", amended
// 2026-10-22).
func strayInDryRun(id string) error {
	return fmt.Errorf("it reports on order %s in a dry-run, which sends no order, so no venue can report on one", id)
}

// neverSent is the rule above for order o; boost holds the orders the owner
// cleared in a Boost run (nil in any other run).
func (o *Order) neverSent(boost *boostRejections) error {
	return neverSent(o.ClientOrderID, o.Mode, boost != nil && boost.cleared[o.ClientOrderID], o.State == LifecycleRetired)
}

// refusedBefore records that the engine refused execution p, and reports
// whether it had refused the same execution (SameExecution) before.
func (b *boostFills) refusedBefore(p event.TargetWeightFillPayload) bool {
	if slices.ContainsFunc(b.refused, p.SameExecution) {
		return true
	}
	b.refused = append(b.refused, p)
	return false
}

// applyClearance applies the owner's clearance as the momentum engine
// does, by event.OrderReports' Clear, so the orders it made terminal there
// are terminal here, and returns the rebalance (the orders' Tag) it
// cleared. A clearance the engine refuses, one it cannot read included,
// clears nothing, returns "" and raises no alert: it is not a venue report.
func applyClearance(e event.Envelope, reports *event.OrderReports) string {
	var p event.RebalanceClearedPayload
	if read(e, clearedVersions, &p) != nil || reports.Clear(p) != nil {
		return ""
	}
	return p.DecisionID
}

// markCleared marks each order that clearance e, which the engine applies,
// names. One that does not read marks nothing, so its orders stay listed.
func markCleared(e event.Envelope, byID map[string]*Order) {
	var p event.RebalanceClearedPayload
	if read(e, clearedVersions, &p) == nil {
		for _, id := range p.ClientOrderIDs {
			if o, ok := byID[id]; ok {
				o.cleared = true
			}
		}
	}
}

// retire applies a retirement (execution.order.retired) as the engine reads
// it: by event.OrderReports' Retire in a momentum run, and in a Boost run
// when it describes a released order no venue has acknowledged and that is
// not retired already, and the Boost count's rule (boostRejections'
// retire, targetweight.BoostVerdicts.Retire) takes it off the orders
// awaiting the venue's word. A retirement the engine would refuse, one that
// cannot be read included, retires nothing and raises no alert of its own:
// the order then stays unacknowledged and is paged as such.
func retire(e event.Envelope, position int, strategyID string, byID map[string]*Order, reports *event.OrderReports, boost *boostRejections) {
	var p event.OrderRetiredPayload
	if read(e, retiredVersions, &p) != nil {
		return
	}
	o, ok := byID[p.ClientOrderID]
	if !ok || !o.Send || o.State == LifecycleAcknowledged || o.State == LifecycleRetired || !p.Describes(o.released()) {
		return
	}
	switch {
	case isMomentum(strategyID):
		if _, err := reports.Retire(p); err != nil {
			return
		}
	case boost != nil:
		if !boost.retire(e) {
			return
		}
	}
	o.State, o.Retirement, o.RetirementDetail, o.RetiredBy, o.RetiredAt = LifecycleRetired, p.Reason, p.Detail, p.RetiredBy, p.RetiredAt
	o.retiredIn = e.ID
	o.retirementNoticeAt = position
}

// released is the order's identity as its release recorded it, for
// event.LimitOrderLifecyclePayload's Describes.
func (o *Order) released() event.OrderReleasedPayload {
	return event.OrderReleasedPayload{ClientOrderID: o.ClientOrderID, AccountID: o.AccountID, InstrumentID: o.InstrumentID,
		Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice}
}

// awaitsVenue reports whether the order is to be sent and is neither
// acknowledged by the venue nor retired.
func (o Order) awaitsVenue() bool {
	return o.Send && o.State != LifecycleAcknowledged && o.State != LifecycleRetired
}

// unacknowledgedKey is the one incident of the order not being acknowledged.
func (o Order) unacknowledgedKey() string {
	return "order-unacknowledged:" + o.ClientOrderID + "@" + o.AccountID
}

func unacknowledgedTitle(o Order) string {
	return fmt.Sprintf("%s: order %s not acknowledged", o.AccountID, o.ClientOrderID)
}

// describe names the order in an alert's text.
func (o Order) describe() string {
	return fmt.Sprintf("%s %s %s, limit %.2f, client order ID %s", o.Side, event.FormatQuantity(o.Quantity, o.QuantityScale), o.InstrumentID, o.LimitPrice, o.ClientOrderID)
}

// handAdvice says why an unacknowledged order is never placed by hand first.
func (o Order) handAdvice() string {
	return fmt.Sprintf("Do not place it by hand: check IBKR for an order whose orderRef is %s first, since a second order with the same tag is unknown to reconciliation (ADR 0019).", o.ClientOrderID)
}

// UnacknowledgedAlerts returns an urgent alert for every order to be sent
// that the venue has not acknowledged within the allowed time of its
// commit, by now, the caller's clock. It is one incident per order, keyed by
// its client order ID, however often the reporter runs. An acknowledged
// order raises nothing; if its alert was already delivered (delivered
// reports a key as sent), a routine notice says it cleared. A retired order
// raises no unacknowledged page: the retirement notice itself is routine and
// never a page, and says it was retired and why (ADR 0026, amendment of
// 2026-10-22). Without a strategy the notice takes the cautious wording
// (UnacknowledgedAlertsFor). When a venue's report in the log names the
// retired order, the notice does not say no venue received it: it says IBKR reported on it and
// to check IBKR, under a key of its own so it is told even after the plain
// notice was delivered; a venue's report that names no order readably, or
// names one not released before it (its ID may be damaged), counts for every
// retired order released before it (ADR 0026, point 2, "Boost", clarified
// 2026-12-16; event.VenueReportNames), never for one released after it. The
// notice says the report is paged separately only when every such report is
// unread and so pages in its own right (UnreadReportAlerts), or repeats a
// Boost execution whose first copy was paged so; one that can be
// read and names no order released before it raises no page, so the notice
// then says it may be the only word of it and to check IBKR (fail closed,
// AGENTS.md; docs/manual/order-lifecycle.md). A Momentum sell
// retired with shares unsold is paged separately by SellEndedAlerts (ADR
// 0026, amendment of 2026-12-05). A
// release with Send false is never sent and never alerts (ADR 0026, point 3,
// "Mode"; ADR 0019, "Alerting").
func UnacknowledgedAlerts(orders []Order, now time.Time, within time.Duration, delivered func(key string) bool) []Alert {
	return UnacknowledgedAlertsFor("", orders, now, within, delivered)
}

// UnacknowledgedAlertsFor is UnacknowledgedAlerts for the run's strategy.
// Only a Momentum run's plain retirement notice says no venue received the
// order. Any other, Boost's or one whose strategy is not given or not known,
// says the engine recorded the retirement and that the order may have
// reached IBKR, and asks for the IBKR check of open orders and executions by
// orderRef: a broker listing the notice does not read may have named the
// order, so the notice never certifies non-delivery (fail closed, AGENTS.md;
// docs/manual/order-lifecycle.md). That notice, and the corrected notice
// after a venue's report for any strategy, show the retirement's reason
// code, never its free-form detail: the adapter's session-over detail says
// the order "is never sent", an owner's reason may say no venue received it,
// and the journal keeps either verbatim. Key, severity and delivery are the
// same for every strategy.
func UnacknowledgedAlertsFor(strategy string, orders []Order, now time.Time, within time.Duration, delivered func(key string) bool) []Alert {
	var out []Alert
	for _, o := range orders {
		if !o.Send {
			continue
		}
		key, order := o.unacknowledgedKey(), o.describe()
		switch {
		case o.State == LifecycleRetired:
			// Told once, whether or not it was paged as unacknowledged first.
			retiredAt := o.RetiredAt.UTC().Format(time.RFC3339)
			var body string
			switch {
			case o.venueReported:
				paged := "The venue's report is paged separately."
				if o.venueReportUnpaged {
					paged = "The venue's report that may be about it raises no page of its own, so this notice may be the only word of it: check IBKR before acting."
				}
				body = fmt.Sprintf("Order %s was retired by %s at %s as not sent (reason: %s), but IBKR reported on it, so it may have reached the venue: check IBKR for an order whose orderRef is %s before acting on it. The engine has stopped counting it and re-plans at its next decision. %s",
					order, o.RetiredBy, retiredAt, o.Retirement, o.ClientOrderID, paged)
			case isMomentum(strategy):
				body = fmt.Sprintf("Order %s was never sent and was retired by %s at %s: %s. No venue received it, so none will acknowledge it; any earlier unacknowledged-order alert for it is answered. The engine re-plans at its next decision.",
					order, o.RetiredBy, retiredAt, o.RetirementDetail)
			default:
				body = fmt.Sprintf("Order %s was retired by %s at %s (reason: %s). The engine recorded this retirement, has stopped counting the order and re-plans at its next decision; any earlier unacknowledged-order alert for it is answered. The order may have reached IBKR: check IBKR open orders and executions by orderRef %s before acting.",
					order, o.RetiredBy, retiredAt, o.Retirement, o.ClientOrderID)
			}
			class := LifecycleNotice
			retiredKey := "order-retired:" + o.ClientOrderID + "@" + o.AccountID
			if o.venueReported {
				// Its own key, so it is told even once the plain notice was
				// delivered: the reporter never resends a delivered key.
				class = LifecycleAcknowledge
				retiredKey = "order-retired-reported:" + o.ClientOrderID + "@" + o.AccountID
			}
			out = append(out, Alert{
				Key: retiredKey, Kind: KindRetired, Lifecycle: class, OpenedAt: o.retirementNoticeAt, Severity: Routine, AccountID: o.AccountID, At: o.RetiredAt,
				Title: fmt.Sprintf("%s: order %s retired (%s)", o.AccountID, o.ClientOrderID, o.Retirement),
				Body:  body,
			})
		case o.State == LifecycleAcknowledged && delivered(key):
			out = append(out, Alert{
				Key: "order-acknowledged:" + o.ClientOrderID + "@" + o.AccountID, Kind: KindAcknowledged, Lifecycle: LifecycleNotice, Severity: Routine, AccountID: o.AccountID, At: o.AcknowledgedAt,
				Title: fmt.Sprintf("%s: order %s acknowledged", o.AccountID, o.ClientOrderID),
				Body:  fmt.Sprintf("The venue reported %s (%s) at %s. The earlier unacknowledged-order alert is cleared.", order, o.Acknowledgement, o.AcknowledgedAt.UTC().Format(time.RFC3339)),
			})
		case o.awaitsVenue() && now.Sub(o.CommittedAt) >= within:
			out = append(out, Alert{
				Key: key, Kind: KindUnacknowledged, Lifecycle: LifecycleOwn, Severity: Urgent, AccountID: o.AccountID, At: now,
				Title: unacknowledgedTitle(o),
				Body:  fmt.Sprintf("Order %s was committed at %s and the venue has not acknowledged it within %s. %s %s", order, o.CommittedAt.UTC().Format(time.RFC3339), within, stateAdvice(o.State), o.handAdvice()),
			})
		}
	}
	return out
}

// stateAdvice says what an unacknowledged order's state means.
func stateAdvice(state OrderState) string {
	if state == LifecycleCommitted {
		return "The log shows no input after it, so the adapter may never have received it: it asks the engine for that input's committed reply again, and the order is served unchanged."
	}
	return "The adapter has received it, so it was sent, lost, or is still waiting at the adapter."
}

// placementProblem reports the first refusal mark the log cannot place in
// its own input's group (ADR 0027): a refusal record filed as an input,
// one whose top-level fields repeat a name ignoring case (the readers
// could each take a different one), one of any version whose envelope
// names no cause or another input than its group's (the engine stamps
// every mark with its input's ID, replay.Stamp), one beside an input of a
// type whose outcome no run records (event.RecordsRefusal, such as a session
// close), which no mark of either version validly names, one
// journalquery.UndeclaredMark does not read strictly (a field its version
// does not declare, such as a version 1 mark stating an outcome, or a
// payload that does not read), or one restart.MisplacedRefusalMarks cannot
// read or place, whether or not an input carries the ID it names. nil
// means every mark is placed.
func placementProblem(entries []journal.Entry) error {
	var input, inputType string // the ID and type of the input whose group the entry is in
	for _, entry := range entries {
		e := entry.Envelope
		if entry.Kind == journal.KindInput && e.Type != event.InputRefusedEventType {
			input, inputType = e.ID, e.Type
			continue
		}
		if e.Type != event.InputRefusedEventType {
			continue
		}
		if entry.Kind == journal.KindInput {
			return fmt.Errorf("%s %s is recorded as an input", e.Type, e.ID)
		}
		if key, repeated := repeatedKey(e.Payload); repeated {
			return fmt.Errorf("%s %s repeats its field %q, ignoring case", e.Type, e.ID, key)
		}
		// The cause is checked whatever the mark's version: UndeclaredMark
		// leaves a version it does not read to the payload readers, which
		// never see the envelope's cause.
		switch {
		case input == "":
			if e.CausationID != "" {
				return fmt.Errorf("%s %s names a cause but follows no input", e.Type, e.ID)
			}
		case e.CausationID != input:
			return fmt.Errorf("%s %s does not name the input %s of its group as its cause", e.Type, e.ID, input)
		case !event.RecordsRefusal(inputType):
			return fmt.Errorf("%s %s is recorded beside %s %s, an input whose outcome no run records", e.Type, e.ID, inputType, input)
		}
		if why := journalquery.UndeclaredMark(e, input); why != "" {
			return fmt.Errorf("%s %s after input %q %s", e.Type, e.ID, input, why)
		}
	}
	misplaced, unreadableID := restart.MisplacedRefusalMarks(entries)
	if unreadableID != nil {
		return unreadableID
	}
	for _, id := range slices.Sorted(maps.Keys(misplaced)) {
		return misplaced[id]
	}
	return nil
}

// repeatedKey reports a top-level field name payload repeats, matched as
// encoding/json matches a field to a struct (Unicode simple case folding),
// and false if none does or payload is no JSON object: an object that does
// not decode is left to the mark readers, which refuse it.
func repeatedKey(payload json.RawMessage) (string, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return "", false
	}
	// payload decoded as an object or null, so its tokens read without
	// error; null holds no name.
	dec := json.NewDecoder(bytes.NewReader(payload))
	_, _ = dec.Token() // the object's opening brace
	seen := map[string]bool{}
	for dec.More() {
		tok, _ := dec.Token()
		name := tok.(string)
		key := foldKey(name)
		if seen[key] {
			return name, true
		}
		seen[key] = true
		var skip json.RawMessage
		_ = dec.Decode(&skip)
	}
	return "", false
}

// foldKey maps each rune of name to the smallest rune of its simple case
// folding orbit, so two names encoding/json matches to one field map to
// one key.
func foldKey(name string) string {
	var b strings.Builder
	for _, r := range name {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		b.WriteRune(least)
	}
	return b.String()
}
