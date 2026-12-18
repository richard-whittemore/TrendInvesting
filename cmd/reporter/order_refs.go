package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// clientOrderID matches the planner's complete ID even inside another key
// (ADR 0026, "Order identity"). Handle it before masking embedded accounts.
var clientOrderID = regexp.MustCompile(`(?i)tw-[0-9a-f]{24}`)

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

// phoneOrders masks surrounding text separately so random hex cannot
// trigger the account matcher (manual "Looking up a phone order reference").
func phoneOrders(text string, key []byte, mask func(string) string) string {
	var b strings.Builder
	start := 0
	for _, loc := range clientOrderID.FindAllStringIndex(text, -1) {
		before := text[start:loc[0]]
		switch {
		case strings.HasSuffix(before, "orderRef is "):
			before = strings.TrimSuffix(before, "orderRef is ") + "orderRef matches "
			if key == nil {
				b.WriteString(mask(before + "the local dashboard entry"))
				start = loc[1]
				continue
			}
			before += "the local lookup for "
		case strings.HasSuffix(before, "client order ID "):
			before = strings.TrimSuffix(before, "client order ID ") + "phone reference "
		case strings.HasSuffix(before, "orderRef "):
			before = strings.TrimSuffix(before, "orderRef ") + "phone reference "
		}
		b.WriteString(mask(before))
		if key == nil {
			b.WriteString(report.Redacted)
		} else {
			b.WriteString(orderReference(key, text[loc[0]:loc[1]]))
		}
		start = loc[1]
	}
	if start == 0 {
		return mask(text)
	}
	b.WriteString(mask(text[start:]))
	return b.String()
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
	f, err := os.Open(*log)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, entries, _, err := report.LoadEntriesWithRecoveryFrom(f)
	if err != nil {
		return err
	}
	match := ""
	for _, entry := range entries {
		for _, id := range clientOrderID.FindAll(entry.Envelope.Payload, -1) {
			if orderReference(key, string(id)) != *ref {
				continue
			}
			if match != "" && match != string(id) {
				return errors.New("ambiguous phone order reference")
			}
			match = string(id)
		}
	}
	if match == "" {
		return errors.New("unknown phone order reference for this state and journal")
	}
	_, err = fmt.Fprintln(out, "orderRef:", match)
	return err
}
