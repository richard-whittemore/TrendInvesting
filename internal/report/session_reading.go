package report

import (
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// afterClose tells the account's readings after a close from its other
// broker snapshots. One is a broker snapshot with an account snapshot of the
// same time before it, as the adapter's batch writes them; one taken during
// the session has none. An account snapshot that does not read proves
// nothing of the broker snapshot after it, which then counts as a reading
// after the close (fail closed, AGENTS.md).
type afterClose struct {
	// accountAsOf is the latest account snapshot's as-of time, and last the
	// latest the account's broker snapshots have had.
	accountAsOf, last time.Time
	// accountUnread holds from an account snapshot that does not read until
	// the account's next broker snapshot, or an account snapshot that reads.
	accountUnread bool
}

// accountSnapshot notes an account snapshot as of asOf, or, with err, one
// that does not read.
func (c *afterClose) accountSnapshot(asOf time.Time, err error) {
	c.accountUnread = err != nil
	if err == nil {
		c.accountAsOf = asOf
	}
}

// brokerSnapshot notes the account's broker snapshot p and reports whether it
// is a reading after the close, and whether it is later than the last one:
// the engine refuses one that is not (risklimit.Gate.ObserveBroker), though
// the log keeps it. Version 1, which states neither a close nor a reason, is
// no such reading.
func (c *afterClose) brokerSnapshot(p event.BrokerSnapshotPayload) (reading, follows bool) {
	follows = p.AsOf.After(c.last)
	if follows {
		c.last = p.AsOf
	}
	beside := c.accountUnread || p.AsOf.Equal(c.accountAsOf)
	c.accountUnread = false
	return p.AsOfClose || p.NotAsOfClose != "" && beside, follows
}

// sessionReading is the reading after the close that belongs to one session:
// the broker snapshot, and the ID of the account snapshot beside it.
type sessionReading struct {
	broker          event.BrokerSnapshotPayload
	accountSnapshot string
}

type readingFailure uint8

const (
	noReadingFailure readingFailure = iota
	readTimeSnapshot
	unreadableBroker
)

// failedReadings indexes the account snapshots excluded from the costs'
// average (manual, "Costs: commissions, fees and interest"). An unreadable
// broker record also rules out a close even at the exact close timestamp.
// Only the adapter's derived ID in the same run proves the pair in that case
// (delivery.py, _entries). An urgent snapshot has no such pair.
func failedReadings(envelopes []event.Envelope, account, strategy string) map[int]readingFailure {
	failed := map[int]readingFailure{}
	accounts := map[string]int{}
	var readings afterClose
	beside := -1
	for i, e := range envelopes {
		switch e.Type {
		case event.TargetWeightConfigurationEventType:
			clear(accounts) // earlier runs are joined at their configurations (pairEarlier)
		case event.AccountSnapshotEventType:
			accounts[e.ID] = i
			p, _, err := readSnapshot(e, strategy)
			readings.accountSnapshot(p.AsOf, err)
			beside = i
		case event.BrokerSnapshotEventType:
			var p event.BrokerSnapshotPayload
			if read(e, brokerSnapshotVersions, &p) != nil {
				if paired, ok := accounts[e.ID+":"+event.AccountSnapshotEventType]; ok {
					failed[paired] = unreadableBroker
				}
				continue
			}
			if p.AccountID != account {
				continue
			}
			if reading, _ := readings.brokerSnapshot(p); reading && !p.AsOfClose && failed[beside] == noReadingFailure {
				failed[beside] = readTimeSnapshot
			}
		}
	}
	return failed
}

// cashCheckOf states in s the cash check of the session closed on date, and
// returns the reading it is from, nil when none is known to be that
// session's (readingOfSession).
func (s *Summary) cashCheckOf(envelopes []event.Envelope, date string) *sessionReading {
	reading, unclear, expected := readingOfSession(envelopes, s.AccountID, s.StrategyID, date)
	s.CashSession, s.CashChecked, s.CashUnchecked, s.CashNotRead = date, false, false, false
	s.CashUncheckedReason, s.CashDrift, s.UnexplainedCash = "", 0, 0
	switch {
	case reading == nil:
		s.CashNotRead = expected
		if unclear != nil {
			s.CashUncheckedReason = unclear.broker.NotAsOfClose
		}
	case reading.broker.AsOfClose:
		s.CashChecked, s.CashDrift, s.UnexplainedCash = true, reading.broker.CashDrift, reading.broker.UnexplainedCash
	default:
		s.CashUnchecked, s.CashUncheckedReason = true, reading.broker.NotAsOfClose
	}
	return reading
}

// LatestCashCheck states in s, in place of its own date's, the cash check of
// the latest session the log records as closed, which CashSession names: for
// the dashboard, whose date is that of the log's latest event and often no
// session's. With no session closed it changes nothing.
func (s *Summary) LatestCashCheck(envelopes []event.Envelope) {
	if date, ok := ClosedSessionDate(envelopes); ok {
		s.cashCheckOf(envelopes, date)
	}
}

// readingOfSession returns the reading after the close that belongs to the
// session closed on date, nil when the log shows none; a failed reading that
// may be that session's, when the log does not show whose it is; and whether
// the log records any session's reading or a close on date at all. A reading is tied
// to its session by the log, never by its own date, which for one taken the
// next morning is a later day:
//
//   - one that stands for the close names it: its as-of time is that close
//     (ADR 0019, amended 2026-10-18);
//   - one that could not is its batch's, whose last close follows the batch's
//     marks, the order the adapter writes them in and closeReadings reads
//     them by. A batch of several files is read once, for its last session
//     (docs/manual/market-data.md), so an earlier session of it has none.
//
// A failed reading whose batch's last close is not yet in the log belongs to
// no session yet. The adapter marks every instrument the last session has a
// bar for, held or not (delivery.py, last_session), so a batch without marks
// is not one it writes today; were there one, a close in it could be its last
// or an earlier session's, so the reading is returned as unclear for each. A
// mark that comes later settles it: the reading is the next close's. When this
// build does not read that close, which then closes no day (ClosedSessionDate),
// the reading is still that close's, so no session's here, and never a later
// one's. A reading that stands for a close but is no later than the last is
// refused by the engine, so it is no session's.
func readingOfSession(envelopes []event.Envelope, account, strategy, date string) (found, unclear *sessionReading, expected bool) {
	var failed *sessionReading
	var readings afterClose
	beside := ""
	marked := false
	for _, e := range envelopes {
		switch e.Type {
		case event.AccountSnapshotEventType:
			p, _, err := readSnapshot(e, strategy)
			readings.accountSnapshot(p.AsOf, err)
			beside = e.ID
		case event.BrokerSnapshotEventType:
			var p event.BrokerSnapshotPayload
			if read(e, brokerSnapshotVersions, &p) != nil || p.AccountID != account {
				continue
			}
			reading, follows := readings.brokerSnapshot(p)
			if !reading {
				continue
			}
			expected = true
			r := &sessionReading{broker: p, accountSnapshot: beside}
			switch {
			case !p.AsOfClose:
				failed, marked = r, false
			case follows:
				failed = nil
				if dateOf(p.AsOf) == date {
					found = r
				}
			}
		case event.MarkRecordedEventType, event.MarkUnavailableEventType:
			marked = true
		case event.SessionClosedEventType:
			on := closesSession(e) && dateOf(e.EventTime) == date
			expected = expected || on
			switch {
			case failed == nil:
			case !marked:
				if on {
					unclear = failed
				}
			default:
				if unclear == failed {
					unclear = nil
				}
				if on {
					found = failed
				}
				failed = nil
			}
		}
	}
	return found, unclear, expected
}
