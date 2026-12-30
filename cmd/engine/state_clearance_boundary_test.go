package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// A clearance after a paper Boost release that would be ambiguous never
// reaches Apply, with the writer off and on. Over the socket, under the
// configured adapter's name, the identity check refuses every clearance
// before lookup or inbox delivery, a clean one exactly as one that repeats
// a key, so the socket admits no ambiguous clearance under that name. In
// the operator inbox, a payload field repeated plainly or with an escape,
// one added with a spelling encoding/json folds, and a repeated key inside
// client_order_ids each stop delivery before the waiting adapter request
// is applied.
// Either way nothing is recorded, nothing pending is delivered or noted,
// and the log reads clean to its previous commit (ADR 0025 point 3;
// ADR 0027, "How it is read"; ADR 0030 §§1, 3; docs/manual/operator.md,
// "The operator inbox").
func TestStateClearanceBoundary(t *testing.T) {
	const foldedField = `"deciſion_id":"decision-other"`
	// Each inbox variant edits the clean clearance's encoded bytes once: the
	// text it replaces, its replacement and the decoder's cause.
	type inboxEdit struct {
		old, new, cause string
	}
	inbox := map[string]inboxEdit{
		"inbox": {`"decision_id":`, `"decision_id":"decision-other","decision_id":`, `duplicate field "decision_id"`},
		"inbox-nested": {`"client_order_ids":[`, `"client_order_ids":[{"client_order_id":"tw-other","client_order_id":"tw-other-2"},`,
			`key "client_order_id" is stated more than once, at client_order_ids[0].client_order_id`},
		"inbox-escaped":   {`"decision_id":`, `"decision\u005fid":"decision-other","decision_id":`, `duplicate field "decision_id"`},
		"inbox-cased":     {`"decision_id":`, `"Decision_id":"decision-other","decision_id":`, `unknown field "Decision_id" (field names are case-sensitive)`},
		"inbox-non-ascii": {`"decision_id":`, foldedField + `,"decision_id":`, `unknown field "deciſion_id" (field names are case-sensitive)`},
	}
	for _, route := range []string{"socket", "socket-clean", "inbox", "inbox-nested", "inbox-escaped", "inbox-cased", "inbox-non-ascii"} {
		t.Run(route, func(t *testing.T) {
			c, o := fsReleased(t, "boost", false)
			at := c.last().EventTime.Add(time.Minute)
			cleared, err := operator.RebalanceCleared(event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: o.Tag,
				ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "cancelled"})
			startCheck(t, err)
			if _, err := operator.Decode(cleared.Encode()); err != nil {
				t.Fatalf("the clean clearance does not decode: %v", err)
			}
			// The waiting adapter request passes identity and continuity and
			// is applied on a control without the ambiguous clearance.
			waiting := c.next(t)
			c.control(t, append(c.inputs[:len(c.inputs):len(c.inputs)], waiting))
			b := &clearanceBoundary{fsCase: c, route: route, waiting: waiting}
			if _, toInbox := inbox[route]; !toInbox {
				in := cleared.Envelope(c.last().Sequence+1, c.comp.strategyVersion, c.comp.configurationHash)
				in.ID, in.Source = "cleared:socket", c.comp.adapter
				raw := string(in.Payload)
				if strings.Count(raw, `"account_id":`) != 1 {
					t.Fatal("wrong clean clearance")
				}
				if route == "socket" {
					in.Payload = []byte(strings.Replace(raw, "{", `{"account_id":"other-account",`, 1))
					in.PayloadHash = event.HashPayload(in.Payload)
				}
				startCheck(t, in.Validate())
				b.request = in
				b.parts = []string{`engine: input "cleared:socket" of type "operator.rebalance.cleared" names source "` + c.comp.adapter +
					`", and this run's configuration names the adapter "` + c.comp.adapter + `": this type is not allowed from that source on the socket`}
			} else {
				edit, raw := inbox[route], string(cleared.Encode())
				if strings.Count(raw, edit.old) != 1 {
					t.Fatal("wrong clean clearance")
				}
				b.file, b.content = cleared.FileName(), []byte(strings.Replace(raw, edit.old, edit.new, 1))
				t.Run("decode", func(t *testing.T) {
					if route == "inbox-non-ascii" {
						// Decode the alias alone so the canonical field cannot mask a missed match.
						var folded event.RebalanceClearedPayload
						startCheck(t, json.Unmarshal([]byte("{"+foldedField+"}"), &folded))
						if folded.DecisionID != "decision-other" {
							t.Fatalf("encoding/json did not match %s to decision_id", foldedField)
						}
					}
					_, err := operator.Decode(b.content)
					requireText(t, err, cleared.ID, edit.cause)
				})
				b.request = waiting
				b.parts = []string{"engine: operator record " + cleared.FileName() + " cannot be decoded", cleared.ID, edit.cause}
				b.parts = append(b.parts, "so it is not settled and the run stops for a person to investigate",
					"(nothing was recorded in this exchange, so the log ends at sequence "+strconv.FormatUint(c.last().Sequence, 10)+")")
			}
			b.switchAt = at.Add(time.Minute)
			for _, mode := range []string{"off", "on"} {
				t.Run(mode, func(t *testing.T) { b.exercise(t, mode == "on") })
			}
		})
	}
}

type clearanceBoundary struct {
	*fsCase
	route, file      string
	content          []byte
	request, waiting event.Envelope
	parts            []string
	switchAt         time.Time
}

func (b *clearanceBoundary) exercise(t *testing.T, enabled bool) {
	c := b.fsCase
	o := c.isolated(t)
	o.operatorDir = filepath.Join(t.TempDir(), "operator")
	makeOperatorInbox(t, o.operatorDir)
	r := c.newRun(t)
	restore := r.install(t, enabled)
	ended := make(chan error, 1)
	stop := startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		err := run(ctx, o, out)
		ended <- err
		return err
	})
	conn, err := net.DialTimeout("unix", o.socketPath, testWaitBound(t))
	startCheck(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	startCheck(t, conn.SetDeadline(time.Now().Add(testWaitBound(t))))
	reader := bufio.NewReader(conn)
	exchange := func(in event.Envelope) transport.Response {
		t.Helper()
		_, err := conn.Write(append(wireBytes(t, in), '\n'))
		startCheck(t, err)
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		var response transport.Response
		startCheck(t, event.DecodeStrict(line, &response))
		return response
	}
	for _, in := range c.inputs[c.startup():] {
		if response := exchange(in); response.Error != nil || response.Envelope == nil || response.Envelope.Sequence != in.Sequence {
			t.Fatalf("reply to %s: %+v", in.ID, response.Error)
		}
	}
	// The good prefix is established before any file is added.
	counts, prior := r.counts(), readFile(t, o.logPath)
	fsFlushed(t, "before the clearance", counts, c.last().Sequence)
	recovered := readStart(t, prior, false, false)
	if enabled && recovered.Entries[len(recovered.Entries)-1].Envelope.ID != "account-state:"+strconv.FormatUint(c.last().Sequence, 10) {
		t.Fatal("the prefix has no final state")
	}
	pending := map[string][]byte{}
	if b.file != "" {
		writeFile(t, filepath.Join(o.operatorDir, b.file), string(b.content))
		pending[b.file] = b.content
	}
	later := writeKillSwitch(t, o.operatorDir, c.cfg.AccountID, b.switchAt, true)
	if b.file != "" && later.FileName() <= b.file {
		t.Fatal("the later instruction does not sort after the clearance")
	}
	pending[later.FileName()] = later.Encode()
	response := exchange(b.request)
	if response.Envelope != nil || response.Error == nil || response.Error.Code != transport.CodeDeciderFailed ||
		response.Error.CausationID != b.request.ID || response.Error.Sequence != 0 {
		t.Fatalf("reply to %s: %+v, want the decider's error without a sequence", b.request.ID, response.Error)
	}
	requireText(t, errors.New(response.Error.Message), b.parts...)
	exit := awaitRunEnd(t, ended)
	var failed *event.ProcessingFailedError
	if exit == nil || !strings.Contains(exit.Error(), response.Error.Message) || errors.As(exit, &failed) ||
		errors.Is(exit, context.Canceled) || errors.Is(exit, context.DeadlineExceeded) {
		t.Fatalf("run = %v, want it stopped by %s", exit, response.Error.Message)
	}
	_ = stop()
	restore()
	if r.counts() != counts {
		t.Fatalf("calls changed from %+v to %+v: nothing may be applied, built, written or synced", counts, r.counts())
	}
	raw := readFile(t, o.logPath)
	if !bytes.Equal(raw, prior) {
		t.Fatal("the log changed after the clearance")
	}
	after := readStart(t, raw, false, false)
	compareStartEntries(t, after.Entries, recovered.Entries)
	if after.FinalRecordHash != recovered.FinalRecordHash {
		t.Fatal("the final hash changed")
	}
	for _, e := range after.Entries {
		if e.Envelope.ID == b.request.ID || e.Envelope.ID == later.ID || e.Envelope.Type == event.RebalanceClearedEventType || e.Envelope.Type == event.InputRefusedEventType {
			t.Fatalf("the log holds %s %s", e.Envelope.Type, e.Envelope.ID)
		}
	}
	checkStartJournal(t, readFile(t, o.outPath), after)
	for name, content := range pending {
		if got, err := os.ReadFile(filepath.Join(o.operatorDir, name)); err != nil || !bytes.Equal(got, content) {
			t.Fatalf("pending %s changed: %v", name, err)
		}
		for _, suffix := range []string{deliveredSuffix, refusedSuffix} {
			if _, err := os.Stat(noteFor(o.operatorDir, name, suffix)); !os.IsNotExist(err) {
				t.Fatalf("a %s note was written for %s (%v)", suffix, name, err)
			}
		}
	}
}
