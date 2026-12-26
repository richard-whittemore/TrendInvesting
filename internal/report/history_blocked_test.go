package report_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

const kindHistoryBlocked = report.Kind("history-blocked")

// blockingListings are the listings after the incident's sale's release that
// the operator tool refuses as able to name it without identifying it, each
// with any record before the release that the case needs. Each returns the
// record that blocks.
var blockingListings = map[string]func(s *stream) event.Envelope{
	"a listing that does not validate": func(s *stream) event.Envelope {
		s.unreadableListing(1)
		return last(s)
	},
	"a listing that is no JSON": func(s *stream) event.Envelope {
		s.listing(1, "broker:broken", event.BrokerSnapshotSchemaVersion, `not json`)
		return last(s)
	},
	"a listing at an unknown version": func(s *stream) event.Envelope {
		s.listing(1, "broker:unknown", 999, `{"account_id":"joint","open_orders":[]}`)
		return last(s)
	},
	"a listing that states a key twice": func(s *stream) event.Envelope {
		s.listing(1, "broker:twice", event.BrokerSnapshotSchemaVersion, `{"account_id":"joint","account_id":"joint","open_orders":[]}`)
		return last(s)
	},
	"an unread run that began before the release": func(s *stream) event.Envelope {
		s.listing(1, "broker:later", event.BrokerSnapshotSchemaVersion, `not json`)
		return last(s)
	},
	"open orders declared unreadable": func(s *stream) event.Envelope {
		s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
		return last(s)
	},
	"open orders declared unreadable again": func(s *stream) event.Envelope {
		s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
		return last(s)
	},
	"a row with no identified order": func(s *stream) event.Envelope {
		s.listing(1, "broker:partial", event.BrokerSnapshotSchemaVersion, `{"account_id":"joint","open_orders":[{"client_order_id":"sale-1","instrument_id":"SPY"},{"instrument_id":"SPY"}]}`)
		return last(s)
	},
}

// beforeRelease are the records a case puts before the incident's sale's
// release: a record that already did not read, or a snapshot whose open
// orders were already unreadable.
var beforeRelease = map[string]func(s *stream){
	"an unread run that began before the release": func(s *stream) {
		s.unreadableListing(0)
	},
	"open orders declared unreadable again": func(s *stream) {
		s.fullSnapshot("joint", 0, event.BrokerComponentOpenOrders)
	},
}

// last is the stream's latest record.
func last(s *stream) event.Envelope { return s.out[len(s.out)-1] }

// blockedBy is the stream with the incident's sale released and then the
// named case's blocking listing, and that listing's record.
func blockedBy(t *testing.T, name string) (*stream, event.Envelope) {
	t.Helper()
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	if before, ok := beforeRelease[name]; ok {
		before(s)
	}
	s.incidentSaleReleased(degradedIncident)
	return s, blockingListings[name](s)
}

// blockedPages are the alerts of the history-blocked kind, in list order.
func blockedPages(alerts []report.Alert) []report.Alert {
	var out []report.Alert
	for _, a := range alerts {
		if a.Kind == kindHistoryBlocked {
			out = append(out, a)
		}
	}
	return out
}

// blockedKey is the history-blocked key of record e for the joint account.
func blockedKey(e event.Envelope) string {
	return fmt.Sprintf("history-blocked:%s:%d@joint", e.ID, e.Sequence)
}

// TestEveryListingThatBlocksTheHistoryRaisesItsPageFromThatRecord: each
// listing after the incident's sale's release that the operator tool refuses
// as able to name the sale raises, from that record, one urgent page whose
// title carries both cues the phone lines' openers name, before that record's
// own snapshot pages; it repeats, never ends within the log, and is never
// History (ADR 0019, amended 2026-10-17, reading 4; docs/manual/restart.md,
// "A listing that could name the sale"; fail closed, AGENTS.md).
func TestEveryListingThatBlocksTheHistoryRaisesItsPageFromThatRecord(t *testing.T) {
	const exact = `{"account_id":"joint","open_orders":[{"broker_order_id":"7","client_order_id":"sale-1","instrument_id":"SPY"}]}`
	afters := map[string]func(s *stream){
		"alone": func(*stream) {},
		"then a clear listing": func(s *stream) {
			s.listing(2, "broker:clear", event.BrokerSnapshotSchemaVersion, `{"account_id":"joint","open_orders":[]}`)
		},
		"then a retirement":     func(s *stream) { s.retiredUnsent("sale-1", "joint") },
		"then an exact listing": func(s *stream) { s.listing(2, "broker:exact", event.BrokerSnapshotSchemaVersion, exact) },
	}
	for name := range blockingListings {
		for after, then := range afters {
			t.Run(name+"/"+after, func(t *testing.T) {
				s, e := blockedBy(t, name)
				if _, err := restart.ReadEndState(toolEntries(s), "joint", "run.log"); err == nil || !strings.Contains(err.Error(), "may list order(s)") {
					t.Fatalf("setup: the tool does not refuse the log over the listing: %v", err)
				}
				var first map[string]report.Alert
				for _, step := range []func(*stream){func(*stream) {}, then} {
					step(s)
					got := map[string]report.Alert{}
					for path, alerts := range readers(t, s, "boost", allPaths...) {
						pages := blockedPages(alerts)
						if len(pages) != 1 {
							t.Fatalf("%s: %d history-blocked alerts, want one: %+v", path, len(pages), pages)
						}
						a := pages[0]
						got[path] = a
						if a.Key != blockedKey(e) {
							t.Errorf("%s: key %q, want %q", path, a.Key, blockedKey(e))
						}
						if a.Class(true) != report.CapitalSafety || a.Class(false) != report.CapitalSafety || a.Attention() != report.ActionNeeded {
							t.Errorf("%s: class %s/%s, attention %s", path, a.Class(true), a.Class(false), a.Attention())
						}
						if a.Severity != report.Urgent || !a.Repeat || a.History || a.Ended {
							t.Errorf("%s: severity %v repeat %v history %v ended %v", path, a.Severity, a.Repeat, a.History, a.Ended)
						}
						for _, cue := range []string{"approval from this history is blocked", "check IBKR by orderRef first"} {
							if !strings.Contains(a.Title, cue) {
								t.Errorf("%s: title %q lacks %q", path, a.Title, cue)
							}
						}
						index := slices.IndexFunc(alerts, func(b report.Alert) bool { return b.Kind == kindHistoryBlocked })
						for i, b := range alerts {
							if strings.HasPrefix(b.Key, "snapshot-record-unread:"+e.ID+":") || strings.HasPrefix(b.Key, "snapshot-unreadable:"+e.ID+"@") {
								if i < index {
									t.Errorf("%s: %s comes before the blocked page", path, b.Key)
								}
							}
						}
					}
					if first == nil {
						first = got
					} else {
						for path, a := range got {
							if a.Body != first[path].Body || a.Title != first[path].Title {
								t.Errorf("%s: a later record changed the blocked page", path)
							}
						}
					}
				}
			})
		}
	}
}

// TestTheBlockedPageIsRaisedExactlyWhereTheToolRefuses: the page exists if
// and only if the operator tool, given no settlements, refuses the log as
// holding a listing that may name the incident's sale (restart.ReadEndState;
// ADR 0019, amended 2026-10-17, reading 4). With settlements the tool can
// refuse where the report holds no block (docs/manual/restart.md).
func TestTheBlockedPageIsRaisedExactlyWhereTheToolRefuses(t *testing.T) {
	check := func(t *testing.T, s *stream) {
		t.Helper()
		_, err := restart.ReadEndState(toolEntries(s), "joint", "run.log")
		refuses := err != nil && strings.Contains(err.Error(), "may list order(s)")
		if err != nil && !refuses {
			t.Fatalf("setup: the tool refuses for another reason: %v", err)
		}
		for path, alerts := range readers(t, s, "boost", allPaths...) {
			if got := len(blockedPages(alerts)) > 0; got != refuses {
				t.Errorf("%s: blocked page = %v, the tool refuses = %v", path, got, refuses)
			}
		}
	}
	t.Run("blockedHistory", func(t *testing.T) { check(t, blockedHistory(t)) })
	for name := range blockingListings {
		t.Run(name, func(t *testing.T) {
			s, _ := blockedBy(t, name)
			check(t, s)
		})
	}
	for history, build := range controlHistories {
		for _, listed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%v", history, listed), func(t *testing.T) {
				s := newStream(t)
				build(s, listed)
				check(t, s)
			})
		}
	}
}

// TestTheBlockedPagePagesOnceForEachGrowth: a later listing that adds no sale
// to those the history holds blocked raises no second page; one that adds a
// sale released since raises a second, keyed by its own record and its place
// in the log, naming every blocked sale, even when it is the same record
// delivered again, and an acknowledgement of the first does not acknowledge
// it (ADR 0019, "Alerting" and amended 2026-10-17, reading 4).
func TestTheBlockedPagePagesOnceForEachGrowth(t *testing.T) {
	t.Run("no growth", func(t *testing.T) {
		s := blockedHistory(t)
		s.listing(2, "broker:broken", event.BrokerSnapshotSchemaVersion, `not json`)
		for path, alerts := range readers(t, s, "boost", allPaths...) {
			if n := len(blockedPages(alerts)); n != 1 {
				t.Errorf("%s: %d blocked pages, want one", path, n)
			}
		}
	})
	grown := map[string]func(s *stream){
		"a later listing": func(s *stream) {
			s.listing(2, "broker:broken", event.BrokerSnapshotSchemaVersion, `not json`)
		},
		"the same record delivered again": func(s *stream) {
			s.listing(2, "broker:first", event.BrokerSnapshotSchemaVersion, `not json`)
		},
	}
	for name, again := range grown {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.listing(1, "broker:first", event.BrokerSnapshotSchemaVersion, `not json`)
			firstKey := blockedKey(last(s))
			s.retiredUnsent("sale-1", "joint")
			s.laterSale(1, "sale-2")
			s.fullSnapshot("joint", 1)
			again(s)
			s.ack("ack:first", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: firstKey, AcknowledgedBy: "owner", AcknowledgedAt: day(2)})
			for path, alerts := range readers(t, s, "boost", allPaths...) {
				pages := blockedPages(alerts)
				if len(pages) != 2 {
					t.Fatalf("%s: %d blocked pages, want two", path, len(pages))
				}
				if pages[0].Key != firstKey || pages[1].Key == firstKey {
					t.Errorf("%s: keys %q, %q", path, pages[0].Key, pages[1].Key)
				}
				if m := pageChecked.FindStringSubmatch(pages[1].Body); len(m) != 2 || m[1] != "sale-1, sale-2" {
					t.Errorf("%s: the second page checks %v, want both sales:\n%s", path, m, pages[1].Body)
				}
				if !pages[0].Acknowledged || pages[1].Acknowledged {
					t.Errorf("%s: acknowledged %v, %v, want only the first", path, pages[0].Acknowledged, pages[1].Acknowledged)
				}
			}
		})
	}
}

// TestTheBlockedPageNamesEveryOrderTheToolNames: the latest blocked page
// sends the owner to check by orderRef at least every order the operator
// tool's refusal says the listing may hold (restart.ReadEndState;
// docs/manual/restart.md, "A listing that could name the sale").
func TestTheBlockedPageNamesEveryOrderTheToolNames(t *testing.T) {
	histories := map[string]func(s *stream){
		"both released before the listing": func(s *stream) {
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.retiredUnsent("sale-1", "joint")
			s.laterSale(1, "sale-2")
			s.unreadableListing(1)
		},
		"the second released after the first listing": func(s *stream) {
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.unreadableListing(0)
			s.retiredUnsent("sale-1", "joint")
			s.laterSale(1, "sale-2")
			s.unreadableListing(1)
		},
		"the same record delivered again": func(s *stream) {
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.listing(1, "broker:first", event.BrokerSnapshotSchemaVersion, `not json`)
			s.retiredUnsent("sale-1", "joint")
			s.laterSale(1, "sale-2")
			s.fullSnapshot("joint", 1)
			s.listing(2, "broker:first", event.BrokerSnapshotSchemaVersion, `not json`)
		},
	}
	for name, build := range histories {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			build(s)
			_, err := restart.ReadEndState(toolEntries(s), "joint", "run.log")
			m := toolListed.FindStringSubmatch(fmt.Sprint(err))
			if len(m) != 2 {
				t.Fatalf("setup: the tool's refusal names no listed orders: %v", err)
			}
			for path, alerts := range readers(t, s, "boost", allPaths...) {
				pages := blockedPages(alerts)
				if len(pages) == 0 {
					t.Fatalf("%s: no blocked page", path)
				}
				got := pageChecked.FindStringSubmatch(pages[len(pages)-1].Body)
				if len(got) != 2 {
					t.Fatalf("%s: the page names no orders to check:\n%s", path, pages[len(pages)-1].Body)
				}
				for _, id := range strings.Split(m[1], ", ") {
					if !slices.Contains(strings.Split(got[1], ", "), id) {
						t.Errorf("%s: the page leaves out %s, which the tool names", path, id)
					}
				}
			}
		})
	}
}

// TestAPageRaisedBeforeTheListingIsFollowedByTheBlockedPage: a page raised
// before the listing keeps its own text, taken when its advice was given, and
// the blocked page comes after it, so its phone line's "if it or any later
// alert says" holds (docs/manual/alerts-and-dashboard.md, "Pushover details";
// ADR 0019, amended 2026-10-17, reading 4).
func TestAPageRaisedBeforeTheListingIsFollowedByTheBlockedPage(t *testing.T) {
	pages := map[string]struct {
		prefix string
		add    func(s *stream)
	}{
		"withheld, values unreadable": {"sale-by-hand:", func(s *stream) { s.saleWithheld(1, "sale-a", event.SaleWithheldUnreadable) }},
		"refused": {"sale-refused:", func(s *stream) {
			s.salePlanned(1, "sale-a")
			s.saleRefused(1, "sale-a", event.RefusedBrokerHolding)
		}},
		"engine state": {"", func(*stream) {}},
	}
	for name, c := range pages {
		t.Run(name, func(t *testing.T) {
			build := func(listed bool) *stream {
				s := newStream(t)
				s.degraded(degradedIncident, "SPY")
				s.incidentSaleReleased(degradedIncident)
				c.add(s)
				if listed {
					s.unreadableListing(2)
				}
				return s
			}
			controls := readers(t, build(false), "boost", allPaths...)
			for path, alerts := range readers(t, build(true), "boost", allPaths...) {
				is := func(a report.Alert) bool {
					if c.prefix == "" {
						return a.Kind == report.KindDegraded
					}
					return strings.HasPrefix(a.Key, c.prefix)
				}
				before := slices.IndexFunc(alerts, is)
				if before < 0 {
					t.Fatalf("%s: no page keyed %s in %v", path, c.prefix, keysOf(alerts))
				}
				control := controls[path][slices.IndexFunc(controls[path], is)]
				if alerts[before].Body != control.Body {
					t.Errorf("%s: the page before the listing changed", path)
				}
				blocked := slices.IndexFunc(alerts, func(a report.Alert) bool { return a.Kind == kindHistoryBlocked })
				if blocked < before {
					t.Errorf("%s: the blocked page (index %d) does not follow %s (index %d)", path, blocked, c.prefix, before)
				}
			}
		})
	}
}

// keysOf are the alerts' keys.
func keysOf(alerts []report.Alert) []string {
	var out []string
	for _, a := range alerts {
		out = append(out, a.Key)
	}
	return out
}
