package report

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// KindFlexReadingMissing is a trading morning with no Flex reading begun:
// the reader never started (a start systemd refused, or its timer not
// running) or failed before it wrote its status file, which its failed unit
// pages too (docs/manual/reconciliation.md, "When no reading ran").
const KindFlexReadingMissing Kind = "flex-reading-missing"

// flexReadingDeadlineHour is the New York hour by which every account's
// reader has fired (ti-flex@.timer and its drop-ins, last at 08:00) and the
// adapter stops waiting for the executions proof (docs/manual/reconciliation.md,
// "The executions proof").
const flexReadingDeadlineHour = 9

// FlexReadingMissingKey is the one key of the alert for instance, so a
// reader that stays unstarted is one episode, paged once.
func FlexReadingMissingKey(instance string) string {
	return string(KindFlexReadingMissing) + ":" + instance
}

// FlexReadingMissing reads the status file beside the Flex ledger at ledger
// and reports an urgent alert when the latest trading morning past its
// deadline has no reading begun: the status file's checked_at is before that
// day in New York. A reading that began, whatever its end, is not this
// alert: a set-aside reading fails its unit, which pages. now is the
// firing's clock, which places the due morning and stamps the alert; clock
// is read after the status file, because the reader stamps checked_at as it
// begins, so a reading begun since now is a reading, not a future stamp. No
// status file, one that cannot be read as the reader writes it, one stamped
// after clock (a clock that stepped back, or a file restored or edited), a
// ledger outside the flex/<instance> folder (as LoadCashLedgerFor refuses),
// or a day the calendar cannot place is no proof of a reading (AGENTS.md:
// fail closed).
func FlexReadingMissing(instance, ledger string, readFile func(string) ([]byte, error), now time.Time, clock func() time.Time) (Alert, bool) {
	day, err := dueMorning(now)
	why := ""
	switch {
	case err != nil:
		why = fmt.Sprintf("the trading calendar cannot place this morning (%v)", err)
	case filepath.Base(filepath.Dir(ledger)) != instance:
		why = fmt.Sprintf("its ledger folder belongs to %s, not %s", filepath.Base(filepath.Dir(ledger)), instance)
	default:
		raw, rerr := readFile(ledger + flexStatusSuffix)
		switch {
		case errors.Is(rerr, fs.ErrNotExist):
			why = "its status file does not exist, so no reading has ever begun"
		case rerr != nil:
			why = fmt.Sprintf("its status file cannot be read: %v", withoutPath(rerr))
		default:
			read := clock()
			status, derr := event.DecodeFlexStatus(raw, instance)
			if derr != nil {
				why = "its status file is not as the reader writes it"
			} else if checked := status.CheckedAt.In(nysecalendar.NewYork); checked.After(read) {
				why = "its last reading began " + checked.Format("2006-01-02 15:04") + " New York, after the reporter's clock as it read the file, so it proves no reading"
			} else if checked.Before(day) {
				why = "its last reading began " + checked.Format("2006-01-02 15:04") + " New York, none since"
			}
		}
	}
	if why == "" {
		return Alert{}, false
	}
	by := "By 09:00 New York on the last trading day"
	if err == nil {
		by = "By 09:00 New York on " + day.Format(time.DateOnly)
	}
	return Alert{
		Key: FlexReadingMissingKey(instance), Kind: KindFlexReadingMissing, Severity: Urgent,
		AccountID: instance, At: now,
		Title: fmt.Sprintf("%s: no Flex reading began on the last trading morning (ti-flex@%s.service)", instance, instance),
		Body: fmt.Sprintf("%s, the Flex reader should have begun a reading; %s. Deposits, withdrawals, costs and the executions proof are not being read. The cause is the secrets locked after a boot (systemd refuses the start), its timer not running, or the reader failing before it wrote its status file; that last one fails its unit, so this page may come with the reader's failed-unit page: read journalctl -u ti-flex@%s first. See docs/manual/reconciliation.md, \"When no reading ran\".",
			by, why, instance),
	}, true
}

// dueMorning is the New York midnight of the latest trading day whose
// deadline has passed at now. The walk back ends at a trading day or at the
// calendar's first year, which is an error.
func dueMorning(now time.Time) (time.Time, error) {
	local := now.In(nysecalendar.NewYork)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, nysecalendar.NewYork)
	for {
		trading, err := nysecalendar.IsTradingDay(day)
		if err != nil {
			return time.Time{}, err
		}
		if trading && !local.Before(time.Date(day.Year(), day.Month(), day.Day(), flexReadingDeadlineHour, 0, 0, 0, nysecalendar.NewYork)) {
			return day, nil
		}
		day = day.AddDate(0, 0, -1)
	}
}
