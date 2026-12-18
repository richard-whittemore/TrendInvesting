package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Free text can only trigger masking. Only a complete structured release
// ID can produce a lookup reference (ADR 0026, "Order identity").
var (
	orderToken    = regexp.MustCompile(`(?i)[a-z0-9_-]*tw-[0-9a-f]{24}[a-z0-9_-]*`)
	clientOrderID = regexp.MustCompile(`^tw-[0-9a-f]{24}$`)
)

// orderKey reads the private instance key for phone references (ADR 0028,
// manual "Looking up a phone order reference"). Only a sending reporter
// holding the firing lock may create it. Never reset damaged state.
func orderKey(state string, create bool) ([]byte, error) {
	if state == "" {
		return nil, errors.New("missing reporter state path")
	}
	path := state + ".orders.key"
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if create && errors.Is(err, os.ErrNotExist) {
		key := make([]byte, 32)
		rand.Read(key)
		return key, writeAtomic(path, key)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode() != 0o600 || info.Size() != 32 {
		return nil, errors.New("expected a private 0600 order key of 32 bytes")
	}
	key, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil || len(key) != 32 {
		return nil, errors.New("unreadable order key")
	}
	if create {
		// A prior rename could have succeeded before a directory sync failed.
		return key, syncDirectory(filepath.Dir(path))
	}
	return key, nil
}

// orderReference hides the account-derived broker ID from offline guesses
// without a growing table of past orders (ADR 0028, ADR 0026 point 2).
func orderReference(key []byte, id string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id))
	return "ord:" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// phoneOrderReference publishes only the order the release names, never
// a match in a diagnostic (manual "Looking up a phone order reference").
func (n notificationSettings) phoneOrderReference(id string) string {
	if !clientOrderID.MatchString(id) {
		return ""
	}
	key, err := orderKey(n.state, true)
	if err != nil {
		if n.warn != nil {
			_, _ = fmt.Fprintf(n.warn, "reporter: order reference redacted: %v\n", err)
		}
		return ""
	}
	return orderReference(key, id)
}

const unreleasedSale = "The program never released this sale. "

func orderGuidance(text string, a report.Alert, mask func(string) string) string {
	if text == "" {
		return text
	}
	masked := mask(text)
	if a.Kind == report.KindSaleByHand {
		return unreleasedSale + masked
	}
	if a.OrderReference != "" {
		return "Use ti-reporter order-ref on the server with " + a.OrderReference + " to retrieve the actual orderRef before checking IBKR. " + masked
	}
	if orderToken.MatchString(text) && a.Kind != report.KindRefusal && a.Kind != report.KindMissingData {
		return "Order reference unavailable. Check the local dashboard before acting. " + masked
	}
	return masked
}

// checkOrderEvidence checks the original payloads before lifecycle deduplication
// (ADR 0026 point 3, manual "Looking up a phone order reference"). The adapter
// reads exact JSON names. Reject duplicate names and case variants even when
// the journal hash is correct. AccountOf and OrderLifecycles check schemas.
func checkOrderEvidence(envelopes []event.Envelope) error {
	releases := make(map[string]event.OrderReleasedPayload)
	for _, e := range envelopes {
		switch e.Type {
		case event.TargetWeightConfigurationEventType:
			var config event.TargetWeightConfigurationPayload
			if err := json.Unmarshal(e.Payload, &config, json.RejectUnknownMembers(true)); err != nil {
				return fmt.Errorf("ambiguous or invalid configuration: %w", err)
			}
		case event.OrderReleasedEventType:
			var release event.OrderReleasedPayload
			if err := json.Unmarshal(e.Payload, &release, json.RejectUnknownMembers(true)); err != nil {
				return fmt.Errorf("ambiguous or invalid release: %w", err)
			}
			if prior, ok := releases[release.ClientOrderID]; ok && prior != release {
				return errors.New("conflicting releases for one client order ID")
			}
			releases[release.ClientOrderID] = release
		}
	}
	return nil
}

// lookupOrderRef returns a unique match in a verified journal without
// creating or changing reporter state (ADR 0017, ADR 0027, manual
// "Looking up a phone order reference"). A match does not prove delivery.
func lookupOrderRef(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("order-ref", flag.ContinueOnError)
	flags.SetOutput(out)
	state := flags.String("state", "", "reporter state path")
	log := flags.String("journal", "", "journal or durable log for the alert")
	ref := flags.String("ref", "", "complete phone order reference")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *log == "" || *state == "" || !strings.HasPrefix(*ref, "ord:") || len(*ref) != 36 || flags.NArg() != 0 {
		return errors.New("usage: ti-reporter order-ref -state <state> -journal <log> -ref ord:<32 hex digits>")
	}
	key, err := orderKey(*state, false)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(*log, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("expected a regular file for the journal")
	}
	_, entries, _, err := report.LoadEntriesWithRecoveryFrom(f)
	if err != nil {
		return err
	}
	// Only a validated release identifies the broker reference. Unread
	// reports and incidental text are not releases (ADR 0026, point 3).
	envelopes := make([]event.Envelope, len(entries))
	for i, entry := range entries {
		envelopes[i] = entry.Envelope
	}
	if err := checkOrderEvidence(envelopes); err != nil {
		return err
	}
	account, strategy, err := report.AccountOf(envelopes)
	if err != nil {
		return err
	}
	orders, _, err := report.OrderLifecycles(entries, strategy)
	if err != nil {
		return err
	}
	match := ""
	for _, order := range orders {
		id := order.ClientOrderID
		if order.AccountID != account || !clientOrderID.MatchString(id) || orderReference(key, id) != *ref {
			continue
		}
		if match != "" && match != id {
			return errors.New("ambiguous phone order reference")
		}
		match = id
	}
	if match == "" {
		return errors.New("unknown phone order reference for this state and journal")
	}
	_, err = fmt.Fprintln(out, "orderRef:", match)
	return err
}
