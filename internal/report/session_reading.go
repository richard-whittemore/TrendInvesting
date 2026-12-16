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

// readingOfSession returns the reading after the close that belongs to the
// session closed on date, nil when the log records none, and whether the log
// records any session's reading or a close on date at all. A reading is tied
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
// no session yet. A reading that stands for a close but is no later than the
// last is refused by the engine, so it is no session's.
func readingOfSession(envelopes []event.Envelope, account, strategy, date string) (*sessionReading, bool) {
	var found, failed *sessionReading
	var readings afterClose
	beside := ""
	marked, expected := false, false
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
			if !closesSession(e) {
				continue
			}
			on := dateOf(e.EventTime) == date
			expected = expected || on
			if failed != nil && marked {
				if on {
					found = failed
				}
				failed = nil
			}
		}
	}
	return found, expected
}
