package report

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// The kinds of the pages an adapter's incomplete-read episode record calls
// for, and of the notice that the record cannot be read (ADR 0019 and ADR
// 0025, amendments of 2026-12-14; docs/manual/ibkr-adapter.md, "A reading of
// positions or cash that stays incomplete").
const (
	KindIncompleteRead           Kind = "incomplete-read"
	KindIncompleteReadDelivery   Kind = "incomplete-read-delivery"
	KindIncompleteReadUnreadable Kind = "incomplete-read-unreadable"
)

// incompleteReadPageAfter is how long a read may stay incomplete before its
// page (ADR 0025, amended 2026-12-14: "60 minutes").
const incompleteReadPageAfter = 60 * time.Minute

// incompleteReadVersion is the one record version read; the adapter writes
// it (adapter/ibkr/incomplete_read.py, EPISODE_VERSION).
const incompleteReadVersion = 1

// incompleteReadNamed is how many waiting deliveries one page names; the
// rest are counted.
const incompleteReadNamed = 5

var incompleteReadKeys = []string{"attempts", "deliveries_waiting", "last_read", "order_due", "reason", "start_known", "started", "version"}

// IncompleteReadKeyPrefix begins the key of every page of an instance's
// incomplete-read episodes, so a firing that finds no record forgets them
// all and the next episode is a new incident (ADR 0019, "Alerting": once per
// incident).
func IncompleteReadKeyPrefix(instance string) string { return "incomplete-read:" + instance + ":" }

// IncompleteReadUnreadableKeyPrefix begins the key of the notice that an
// instance's record cannot be read.
func IncompleteReadUnreadableKeyPrefix(instance string) string {
	return "incomplete-read-unreadable:" + instance
}

type episode struct {
	Version           json.RawMessage `json:"version"`
	Started           string          `json:"started"`
	StartKnown        bool            `json:"start_known"`
	Attempts          json.RawMessage `json:"attempts"`
	LastRead          string          `json:"last_read"`
	Reason            string          `json:"reason"`
	DeliveriesWaiting []string        `json:"deliveries_waiting"`
	OrderDue          string          `json:"order_due"`
}

// IncompleteReadAlerts returns the pages the adapter's episode record raw
// calls for at now: one when the read has stayed incomplete for 60 minutes,
// at once when the record's start is unknown or the wall clock is before the
// record's latest read (a backward step, so the elapsed time is not
// trusted), and one at once naming the deliveries waiting behind the read;
// neither cancels the other (ADR 0025, amended 2026-12-14, clarifications 3
// and 4). Each is keyed by the episode's start, so the caller's once-per-key
// de-dup sends each once per episode; the deliveries' page is keyed by their
// set too, so it is sent again only when another delivery starts waiting. A record of any other shape than the
// adapter writes is an error: the caller says so rather than stay silent.
func IncompleteReadAlerts(instance string, raw []byte, now time.Time) ([]Alert, error) {
	e, started, lastRead, err := decodeEpisode(raw)
	if err != nil {
		return nil, err
	}
	since := "an unknown time"
	if e.StartKnown {
		since = e.Started
	}
	detail := fmt.Sprintf("Latest read %s, %s reads in this episode: %s. %s", e.LastRead, e.Attempts, e.Reason, adapterMeanwhile(e.Reason))
	if e.OrderDue != "" {
		detail += " An order is due (" + e.OrderDue + "), so after three reads in a row the adapter stops for a person."
	}
	key := IncompleteReadKeyPrefix(instance) + e.Started
	var out []Alert
	if !e.StartKnown || now.Sub(started) >= incompleteReadPageAfter || now.Before(lastRead) {
		out = append(out, Alert{Key: key + ":60m", Kind: KindIncompleteRead, Severity: Urgent, AccountID: instance, At: now,
			Title: fmt.Sprintf("%s: waiting for a complete IBKR reading since %s", instance, since),
			Body:  "IBKR has not given a complete reading of the account's positions or cash since " + since + ". " + detail})
	}
	deliveries := append([]string(nil), e.DeliveriesWaiting...)
	sort.Strings(deliveries)
	deliveries = slices.Compact(deliveries)
	if len(deliveries) == 0 {
		return out, nil
	}
	set := sha256.Sum256([]byte(strings.Join(deliveries, "\n")))
	named := deliveries
	if len(named) > incompleteReadNamed {
		named = append(append([]string(nil), named[:incompleteReadNamed]...), fmt.Sprintf("and %d more", len(deliveries)-incompleteReadNamed))
	}
	out = append(out, Alert{Key: key + ":delivery:" + hex.EncodeToString(set[:8]), Kind: KindIncompleteReadDelivery, Severity: Urgent, AccountID: instance, At: now,
		Title: incompleteReadDeliveryTitle(instance, deliveries),
		Body:  "Waiting behind a reading incomplete since " + since + ": " + strings.Join(named, ", ") + ". Each goes to the engine once a read is complete and matched. " + detail})
	return out, nil
}

// How the adapter begins the reason of an episode of cut-off readings, and
// what joins an incomplete start or reconnect read to one
// (adapter/ibkr/incomplete_read.py, AFTER_CLOSE, OWED_CUT_OFF and _SINCE).
const (
	reasonAfterClose = "the reading after the close "
	reasonOwedCutOff = "the reconciliation owed after the start or reconnect was cut off: "
	reasonSince      = "; since then, at a start or reconnect: "
)

// adapterMeanwhile says what the adapter does while an episode with this
// reason lasts. After an incomplete start or reconnect read it keeps its link
// and reads again after a back-off (ADR 0025, amended 2026-12-14); after a
// reading that IBKR cut off it makes the link again and reads at once (ADR
// 0025, clarification of 2026-12-15). One episode can hold both.
func adapterMeanwhile(reason string) string {
	if !strings.HasPrefix(reason, reasonAfterClose) && !strings.HasPrefix(reason, reasonOwedCutOff) {
		return "The adapter keeps its link; nothing is sent to the engine or IBKR until a read is complete and matched, and reads again every 30 minutes (ADR 0025, amended 2026-12-14)."
	}
	text := "When IBKR cuts such a reading off, the adapter makes its link again and takes the reading again at once, unless the reason above says no reading is taken now; what waits for the reading is not delivered until IBKR finishes it (ADR 0025, clarification of 2026-12-15)."
	if strings.Contains(reason, reasonSince) {
		text += " A start or reconnect read left incomplete is taken again after 1, 5 and 15 minutes, then every 30 minutes."
	}
	return text
}

// cardTime is how the dashboard's card gives a time, in UTC.
const cardTime = "2006-01-02 15:04Z"

// IncompleteReadWaiting is the dashboard's line for the open episode the
// adapter's record raw holds: since when the adapter waits, to the minute in
// UTC as the card gives its times, after how many incomplete reads, and when
// the latest was, so a record a stopped adapter left shows its age. A start
// the adapter marked unknown is said so, never shown as a time (ADR 0025,
// amended 2026-12-14, clarification 4). A record of any other shape
// than the adapter writes, one without a latest read included, is an error,
// as for IncompleteReadAlerts; a value of the wrong kind is said in plain
// words, since the line is for the page's reader.
func IncompleteReadWaiting(raw []byte) (string, error) {
	e, started, lastRead, err := decodeEpisode(raw)
	var kind *json.UnmarshalTypeError
	if errors.As(err, &kind) {
		key, _, _ := strings.Cut(kind.Field, ".")
		return "", fmt.Errorf("incomplete-read record: %s is not the kind of value the adapter writes", key)
	}
	if err != nil {
		return "", err
	}
	since := "an unknown time"
	if e.StartKnown {
		since = started.UTC().Format(cardTime)
	}
	attempts := string(e.Attempts) + " attempts"
	if attempts == "1 attempts" {
		attempts = "1 attempt"
	}
	return fmt.Sprintf("waiting for a complete IBKR reading since %s (%s, latest read %s)", since, attempts, lastRead.UTC().Format(cardTime)), nil
}

// incompleteReadDeliveryTitle names the one delivery waiting, or counts them.
func incompleteReadDeliveryTitle(instance string, deliveries []string) string {
	if len(deliveries) > 1 {
		return fmt.Sprintf("%s: %d deliveries wait for a complete IBKR reading", instance, len(deliveries))
	}
	return fmt.Sprintf("%s: delivery %s waits for a complete IBKR reading", instance, deliveries[0])
}

// IncompleteReadUnreadableAlert is the one operational notice that the
// adapter's episode record is there but cannot be read: a fault is not a
// reason for silence (ADR 0019, "Alerting").
func IncompleteReadUnreadableAlert(instance, reason string, now time.Time) Alert {
	return Alert{Key: IncompleteReadUnreadableKeyPrefix(instance), Kind: KindIncompleteReadUnreadable, Severity: Urgent, AccountID: instance, At: now,
		Title: fmt.Sprintf("%s: the reporter cannot read the adapter's incomplete-read record", instance),
		Body:  "The adapter's record of an incomplete IBKR reading is there but cannot be read (" + reason + "), so a 60-minute or waiting-delivery page may not be sent. Check the adapter's journal for 'waiting for a complete IBKR reading'."}
}

// decodeEpisode reads raw as exactly the adapter's record: one JSON object
// with each key once and no other, of version 1, with UTC times ending in Z
// and attempts of 1 or more, last_read not before started, and each delivery
// named by non-empty text (adapter/ibkr/incomplete_read.py, read_episode,
// refuses the same records).
func decodeEpisode(raw []byte) (e episode, started, lastRead time.Time, err error) {
	if err := exactKeys(raw, incompleteReadKeys); err != nil {
		return e, time.Time{}, time.Time{}, err
	}
	if err := event.DecodeStrict(raw, &e); err != nil {
		return e, time.Time{}, time.Time{}, fmt.Errorf("incomplete-read record: %w", err)
	}
	if string(e.Version) != fmt.Sprint(incompleteReadVersion) {
		return e, time.Time{}, time.Time{}, fmt.Errorf("incomplete-read record: version is not %d", incompleteReadVersion)
	}
	if n, err := strconv.Atoi(string(e.Attempts)); err != nil || n < 1 || string(e.Attempts) != strconv.Itoa(n) {
		return e, time.Time{}, time.Time{}, errors.New("incomplete-read record: attempts is not a count of 1 or more")
	}
	if started, err = utcInstant(e.Started, "started"); err != nil {
		return e, time.Time{}, time.Time{}, err
	}
	if lastRead, err = utcInstant(e.LastRead, "last_read"); err != nil {
		return e, time.Time{}, time.Time{}, err
	}
	if lastRead.Before(started) {
		return e, time.Time{}, time.Time{}, errors.New("incomplete-read record: last_read is before started")
	}
	for _, id := range e.DeliveriesWaiting {
		if id == "" {
			return e, time.Time{}, time.Time{}, errors.New("incomplete-read record: a delivery is null or empty")
		}
	}
	return e, started, lastRead, nil
}

func utcInstant(s, key string) (time.Time, error) {
	if !strings.HasSuffix(s, "Z") {
		return time.Time{}, fmt.Errorf("incomplete-read record: %s is not a UTC time ending in Z", key)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("incomplete-read record: %s is not a UTC time", key)
	}
	return t, nil
}

// exactKeys refuses raw unless it is one JSON object holding each of keys
// once, none of them null, and nothing after it. A null value is refused
// here; a null inside deliveries_waiting decodes to empty text, which
// decodeEpisode refuses.
func exactKeys(raw []byte, keys []string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return errors.New("incomplete-read record: not whole JSON")
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return errors.New("incomplete-read record: not a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return errors.New("incomplete-read record: not whole JSON")
		}
		name, _ := tok.(string)
		if seen[name] {
			return fmt.Errorf("incomplete-read record: %q given twice", name)
		}
		seen[name] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return errors.New("incomplete-read record: not whole JSON")
		}
		if string(skip) == "null" {
			return fmt.Errorf("incomplete-read record: %q is null", name)
		}
	}
	if _, err := dec.Token(); err != nil {
		return errors.New("incomplete-read record: not whole JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("incomplete-read record: text after the object")
	}
	if len(seen) != len(keys) {
		return errors.New("incomplete-read record: not exactly the record's keys")
	}
	for _, k := range keys {
		if !seen[k] {
			return fmt.Errorf("incomplete-read record: %q missing", k)
		}
	}
	return nil
}
