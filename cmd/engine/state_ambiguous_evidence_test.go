package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// Compare complete lines with independent record numbers, links and group
// boundaries before asking either reader to interpret them. Each format's
// chain starts from its own canonical header; the journal's spans the
// inputs' event times and has no commits (ADRs 0017 and 0027 §2). Returns
// the repeated-key finding a reader must report for the last input and,
// for the log, the final committed record hash recomputed here.
func ambRaw(t *testing.T, h journal.LogHeader, want []journal.Entry, raw []byte, log bool, k event.KeyFinding) (veto journal.RepeatedKeyError, final string) {
	t.Helper()
	start, end := want[0].Envelope.EventTime, want[0].Envelope.EventTime
	for _, e := range want {
		if e.Kind == journal.KindInput {
			if e.Envelope.EventTime.Before(start) {
				start = e.Envelope.EventTime
			}
			if e.Envelope.EventTime.After(end) {
				end = e.Envelope.EventTime
			}
		}
	}
	var header any = journal.NewHeader(h.ConfigurationHash, h.StrategyVersion, start, end)
	prefix := "envelope.payload."
	if log {
		header = h
		prefix = "record." + prefix
	}
	var fields map[string]any
	startCheck(t, json.Unmarshal(startJSON(t, header), &fields))
	hash := sha256.Sum256(event.CanonicalBytes(fields))
	lines := bytes.Split(raw, []byte("\n"))
	line, offset := 0, 0
	check := func(v any) {
		t.Helper()
		var expected bytes.Buffer
		enc := json.NewEncoder(&expected)
		enc.SetEscapeHTML(false)
		startCheck(t, enc.Encode(v))
		if line >= len(lines) || !bytes.Equal(lines[line], bytes.TrimSuffix(expected.Bytes(), []byte("\n"))) {
			t.Fatalf("wrong raw line %d (log=%t)", line+1, log)
		}
		offset += len(lines[line]) + 1
		line++
	}
	check(header)
	for i, e := range want {
		if e.Kind == journal.KindInput {
			veto = journal.RepeatedKeyError{Line: line + 1, Offset: int64(offset), Path: prefix + k.Path, Key: k.Key, Quoted: k.Quoted, NonASCII: k.NonASCII}
		}
		hash = sha256.Sum256(append(append(hash[:], e.Kind...), event.CanonicalEnvelopeBytes(e.Envelope)...))
		rec := journal.Record{Sequence: uint64(i + 1), Kind: e.Kind, Envelope: e.Envelope, RecordHash: fmt.Sprintf("sha256:%x", hash)}
		if !log {
			check(rec)
			continue
		}
		check(struct {
			Record journal.Record `json:"record"`
		}{rec})
		if i+1 == len(want) || want[i+1].Kind == journal.KindInput {
			check(map[string]any{"commit": struct {
				Sequence uint64 `json:"sequence"`
				Hash     string `json:"record_hash"`
			}{rec.Sequence, rec.RecordHash}})
			final = rec.RecordHash
		}
	}
	if line != len(lines)-1 || offset != len(raw) {
		t.Fatal("extra, torn or stopped-marker bytes after the refusal group")
	}
	return veto, final
}

func ambVeto(t *testing.T, err error, want journal.RepeatedKeyError) {
	t.Helper()
	var got *journal.RepeatedKeyError
	if !errors.As(err, &got) || got == nil || *got != want {
		t.Fatalf("reader returned %v, want %+v", err, want)
	}
}

// A valid chain does not override the refusal: every normal reader
// refuses the line and returns nothing usable (ADR 0027, "How it is read").
func ambReaders(t *testing.T, raw, written []byte, lv, jv journal.RepeatedKeyError) {
	t.Helper()
	recovered, err := journal.RecoverLog(bytes.NewReader(raw))
	ambVeto(t, err, lv)
	_, records, err := journal.Read(bytes.NewReader(written))
	ambVeto(t, err, jv)
	verified, err := journal.Verify(bytes.NewReader(written))
	ambVeto(t, err, jv)
	if len(recovered.Entries) != 0 || len(records) != 0 || verified.RecordCount != 0 {
		t.Fatal("a reader returned partial evidence")
	}
}

// Both starts read the log directory before replay or approval checks and
// stop at the repeated-key reader for a person, keeping the log in place
// (docs/manual/restart.md, "The stop sentence"; docs/runbooks/durable-log.md,
// "A log that repeats a key").
func (c *ambCase) restartVetoes(t *testing.T, raw []byte, veto journal.RepeatedKeyError, final string) {
	t.Helper()
	if !strings.HasPrefix(final, "sha256:") {
		t.Fatal("no final committed record hash")
	}
	for _, mode := range []string{"resume", "fresh"} {
		o := c.isolated(t)
		const name = "latest.log"
		src := filepath.Join(filepath.Dir(o.logPath), name)
		startCheck(t, os.WriteFile(src, raw, 0o600))
		o.resumePath, o.approvalPath = src, ""
		if mode == "fresh" {
			at := c.last().EventTime.AddDate(0, 0, 1)
			o.resumePath, o.asOf = "", at.Format(time.RFC3339)
			a := event.OperatorRunApprovedPayload{AccountID: c.cfg.AccountID, ApprovedAt: at.Add(-time.Minute), ApprovedBy: "owner",
				PreviousLog: name, PreviousLogFinalHash: final}
			if c.cfg.StrategyID == "momentum" {
				a.Momentum = &event.MomentumStateInForce{}
			} else {
				a.Boost.Latched = new(false)
			}
			startCheck(t, a.Validate())
			startCheck(t, a.ValidateSchema(event.OperatorRunApprovedSchemaVersion))
			o.approvalPath = writeJSON(t, "fresh.json", a)
		}
		var output bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), testWaitBound(t))
		err := run(ctx, o, &output)
		cancel()
		ambVeto(t, err, veto)
		if !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "stop for a person, keep the log unchanged, and do not quarantine") ||
			strings.Contains(output.String(), "listening on ") || !bytes.Equal(readFile(t, src), raw) {
			t.Fatalf("%s: %v", mode, err)
		}
		for _, path := range []string{o.logPath, o.outPath, filepath.Dir(o.socketPath)} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s created %s", mode, path)
			}
		}
	}
}
