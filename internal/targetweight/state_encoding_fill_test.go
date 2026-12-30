package targetweight_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// Count entry separately from successful return. A rejected append may
// not even attempt a flush (ADR 0027 §4, ADR 0030 §1).
type encodingFile struct {
	*ambFile
	attempts int
}

func (s *encodingFile) Sync() error {
	s.attempts++
	return s.ambFile.Sync()
}

func (f *ambFixture) encodingPrefix(t *testing.T, on bool) (*ambRun, *encodingFile, []byte) {
	p := &ambProbe{Handler: f.handler(t)}
	var h replay.Handler = p
	if on {
		h = targetweight.WithAccountState(p, func(result targetweight.StateResult) (event.AccountStatePayload, error) {
			p.builds++
			return f.state(result.Input), nil
		})
	}
	if _, ok := h.(journal.AccountStateWriter); ok != on {
		t.Fatal("wrong writer opt-in")
	}
	file, err := os.CreateTemp(t.TempDir(), "encoding-*.log")
	ambOK(t, err)
	t.Cleanup(func() { _ = file.Close() })
	sink := &encodingFile{ambFile: &ambFile{File: file}}
	log, err := journal.CreateLog(sink, f.header)
	ambOK(t, err)
	r := &ambRun{probe: p, file: sink.ambFile, rec: &ambRecorder{Recorder: journal.NewDurableRecorder(h, log, journal.DefaultMaxRecords)}}
	r.engine, err = replay.New(r.rec)
	ambOK(t, err)
	for i, in := range f.inputs {
		ds := slices.Clone(f.decisions[i])
		if on && i > 0 {
			state := f.state(in)
			if i == 1 {
				state.Start = &event.StateStart{ConfigurationInputID: f.inputs[0].ID, ApprovalDisposition: "accepted", AcceptedApprovalID: &in.ID}
				state.Standing[0].AcceptedApprovalID = &in.ID
			}
			ds = append(ds, ambEmission(t, in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, state))
		}
		want := r.group(t, in, ds)
		got, err := r.engine.Apply(t.Context(), ambClone(in))
		ambOK(t, err)
		if !slices.EqualFunc(got, want, func(a, b event.Envelope) bool { return reflect.DeepEqual(a, b) }) {
			t.Fatalf("wrong decisions at %d", i+1)
		}
		r.lookup(t, in, want, "")
	}
	prior := f.intact(t, r, on)
	if sink.attempts != sink.syncs {
		t.Fatal("incomplete prefix flush")
	}
	return r, sink, prior
}

func (f *ambFixture) adopted(t *testing.T, in event.Envelope) *targetweight.Handler {
	t.Helper()
	ambOK(t, in.Validate())
	var p event.BrokerSnapshotPayload
	ambOK(t, event.DecodeStrict(in.Payload, &p))
	ambOK(t, p.ValidateSchema(1))
	ambOK(t, p.Validate())
	h := f.twin(t)
	if out := mustApply(t, h, ambClone(in)); len(out) != 0 || !h.Counted() {
		t.Fatal("clean IRA reading should be counted silently")
	}
	return h
}

// A silent observation still changes the gate. Prove both the ID and
// the reading survive, then compare every field after refusal (ADR 0030 §3).
func TestStateEncodingSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		depth  int
		suffix string
	}{
		{"depth_9998", 9998, ""},
		{"depth_9999", 9999, ""},
		{"plain_ascii", 0, "a"},
		{"literal_less_than", 0, "<"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := ambSetup(t, "momentum", "snapshot")
			clean := ambClone(f.clean)
			clean.Source, clean.CorrelationID = event.AdapterIBKR, ""
			if clean.Sequence != 4 || f.inputs[2].Type != event.AccountSnapshotEventType || clean.SchemaVersion != 1 {
				t.Fatal("wrong book prefix")
			}
			var p event.BrokerSnapshotPayload
			ambOK(t, event.DecodeStrict(clean.Payload, &p))
			if tc.suffix != "" {
				clean.ID = "broker:" + strings.Repeat(tc.suffix, 600000)
				p.Positions = []event.BrokerPosition{{InstrumentID: "SPY", Quantity: 1}}
			}
			set := func(in event.Envelope, p event.BrokerSnapshotPayload) event.Envelope {
				b, err := json.Marshal(p)
				ambOK(t, err)
				in.Payload, in.PayloadHash = b, event.HashPayload(b)
				return in
			}
			clean = set(clean, p)
			accepted := f.adopted(t, clean)
			other := ambClone(clean)
			other.ID = "broker:other"
			p.NetLiquidation++
			if targetweight.SameState(accepted, f.adopted(t, other)) || targetweight.SameState(accepted, f.adopted(t, set(clean, p))) {
				t.Fatal("stored broker ID or reading invisible")
			}
			other.Sequence++
			ambOK(t, other.Validate())
			if _, err := accepted.Apply(t.Context(), other); err == nil || !strings.Contains(err.Error(), "does not follow the last,") {
				t.Fatal("same-time broker reading did not encounter the saved reading")
			}
			in := ambClone(clean)
			if tc.depth > 0 {
				in = withExtension(clean, deepExtension(tc.depth))
			} else {
				in.Payload = bytes.Replace(clean.Payload, []byte(`"quantity":1`), []byte(`"quantity":1,"quantity":2`), 1)
				in.PayloadHash = event.HashPayload(in.Payload)
			}
			f.encodingRefusal(t, clean, in, tc.depth)
		})
	}
}

func (f *ambFixture) encodingRefusal(t *testing.T, clean, in event.Envelope, depth int) {
	ambOK(t, in.Validate())
	finding, err := event.WalkKeys(in.Payload, 9997)
	cause := in.Type + " payload cannot be walked for repeated keys, so it is refused whole"
	duplicate := event.KeyFinding{Key: "quantity", Path: "positions[0].quantity", Quoted: true}
	if depth == 0 {
		if err != nil || finding == nil || *finding != duplicate || bytes.Count(in.Payload, []byte(`"quantity":1,"quantity":2`)) != 1 {
			t.Fatal("wrong nested duplicate")
		}
		cause = in.Type + ` payload: key "quantity" is stated more than once, at positions[0].quantity`
	} else {
		if finding != nil || err == nil || err.Error() != "the line nests deeper than the 9997 levels a line may take" {
			t.Fatal("wrong depth refusal")
		}
		if finding, err = event.WalkKeys(in.Payload, 10000); err != nil || finding != nil || !json.Valid(in.Payload) || !bytes.HasPrefix(in.Payload, []byte("{"+deepExtension(depth)+",")) {
			t.Fatal("wrong deep payload")
		}
	}
	reason := fmt.Sprintf("the engine refused %s %s, so its state needs investigation: %s", in.Type, in.ID, cause)
	mark := ambEmission(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
	for _, mode := range []string{"direct", "off", "on"} {
		t.Run(mode, func(t *testing.T) {
			expected := f.twin(t)
			var r *ambRun
			var sink *encodingFile
			var prior []byte
			var actual *targetweight.Handler
			if mode == "direct" {
				actual = f.twin(t)
			} else {
				r, sink, prior = f.encodingPrefix(t, mode == "on")
				actual = r.probe.Handler
			}
			if !targetweight.SameState(actual, expected) {
				t.Fatal("prefix differs")
			}
			var out, stamped []event.Envelope
			var inner, wrapped error
			if r == nil {
				out, inner = actual.Apply(t.Context(), ambClone(in))
			} else {
				calls, builds := r.probe.calls, r.probe.builds
				stamped, wrapped = r.engine.Apply(t.Context(), ambClone(in))
				if r.probe.calls != calls+1 || r.probe.builds != builds || !reflect.DeepEqual(r.probe.input, in) {
					t.Fatal("wrong target calls or bytes")
				}
				out, inner = r.probe.out, r.probe.err
			}
			var failed *event.ProcessingFailedError
			if !errors.As(inner, &failed) || !failed.Refused || failed.InputID != in.ID || failed.InputType != in.Type || failed.Err == nil || failed.Err.Error() != cause || !errors.Is(inner, failed.Err) || inner.Error() != reason || !reflect.DeepEqual(out, []event.Envelope{mark}) {
				t.Fatal("wrong typed refusal or unstamped mark")
			}
			expected.ExpectUncounted(f.ids)
			if actual.Counted() || !targetweight.SameState(actual, expected) {
				t.Fatal("refusal changed the handler beyond permitted naming")
			}
			if len(f.ids) > 0 {
				f.checkNames(t, actual)
			} else {
				adopted := f.adopted(t, clean)
				adopted.ExpectUncounted(nil)
				if adopted.Counted() || targetweight.SameState(adopted, expected) {
					t.Fatal("missed substituted broker reading")
				}
			}
			if r == nil {
				return
			}
			want := r.group(t, in, []event.Envelope{mark})
			entries := r.rec.Entries()
			if !reflect.DeepEqual(entries, r.want) || !errors.Is(wrapped, r.rec.err) || !errors.Is(r.rec.err, failed) || !errors.Is(wrapped, failed.Err) {
				t.Fatal("lost held pair or original cause")
			}
			text, err := event.RefusalMarkReason(in, want[0])
			ambOK(t, err)
			marks := journal.Refusals(entries)
			if m, ok := marks[len(entries)-2]; !ok || len(marks) != 1 || m.Damaged != nil || m.Reason != reason || text != reason {
				t.Fatal("wrong held refusal")
			}
			if depth == 0 && strings.HasSuffix(in.ID, "a") {
				if sink.attempts != len(f.inputs)+2 || !reflect.DeepEqual(r.rec.out, out) || !reflect.DeepEqual(stamped, want) {
					t.Fatal("commit lost mark or flush")
				}
				r.lookup(t, in, want, reason)
				raw, j := r.recordings(t, f.header)
				if !bytes.HasPrefix(raw, prior) {
					t.Fatal("changed prefix")
				}
				lv := r.raw(t, f.header, raw, true, duplicate)
				jv := r.raw(t, f.header, j, false, duplicate)
				got, err := journal.RecoverLog(bytes.NewReader(raw))
				ambVeto(t, err, lv)
				_, records, err := journal.Read(bytes.NewReader(j))
				ambVeto(t, err, jv)
				verified, err := journal.Verify(bytes.NewReader(j))
				ambVeto(t, err, jv)
				if len(got.Entries) != 0 || records != nil || verified.RecordCount != 0 {
					t.Fatal("reader returned partial records")
				}
				return
			}
			raw, err := os.ReadFile(r.file.Name())
			ambOK(t, err)
			diagnostic := "journal: encode line:"
			if depth == 0 {
				diagnostic = "journal: entry 2 of a durable log group encodes to"
			}
			var d *journal.DurabilityError
			if _, ok := r.rec.Committed(in.ID); ok || !r.rec.Failed() || r.rec.out != nil || stamped != nil || !errors.As(wrapped, &d) || d.Input != in.ID || !strings.Contains(d.Err.Error(), diagnostic) {
				t.Fatal("failed log encoding released a decision or lost its cause")
			}
			n := len(f.inputs) + 1
			if sink.attempts != n || sink.syncs != n || len(sink.writes) != n || !bytes.Equal(raw, prior) {
				t.Fatal("failed append touched durable evidence")
			}
		})
	}
}

// Only possible naming may change on the unwalkable fill. A full,
// clean buy would credit exactly one order (ADR 0030 §3, ADR 0026 point 5).
func TestStateEncodingDeepFill(t *testing.T) {
	f := ambSetup(t, "momentum", "fill")
	t.Logf("silent buys %v", f.ids)
	clean := f.clean
	var p event.TargetWeightFillPayload
	ambOK(t, event.DecodeStrict(clean.Payload, &p))
	ambOK(t, p.ValidateSchema(clean.SchemaVersion))
	if clean.CorrelationID != "explicit" || clean.SchemaVersion != p.SchemaVersion() {
		t.Fatal("wrong fill control")
	}
	h := f.twin(t)
	mustApply(t, h, clean)
	if !h.Counted() {
		t.Fatal("clean buy not counted")
	}
	for _, id := range f.ids {
		o, ok := h.MomentumOrder(id)
		if !ok {
			t.Fatal("missing order")
		}
		if id == p.ClientOrderID {
			if !o.Terminal || !o.Venue || o.Filled != p.Quantity || h.GateFilled(id) != p.Quantity || len(o.Fills) != 1 || !reflect.DeepEqual(o.Fills[p.FillID], p) {
				t.Fatal("clean full buy not credited exactly")
			}
		} else if o.Terminal || o.Venue || o.Filled != 0 || h.GateFilled(id) != 0 || len(o.Fills) != 0 {
			t.Fatal("clean fill changed another buy")
		}
	}
	in := withExtension(ambClone(clean), deepExtension(9998))
	ambNames(t, clean, in, f.ids, p.ClientOrderID)
	f.encodingRefusal(t, clean, in, 9998)
}

func (f *ambFixture) checkNames(t *testing.T, actual *targetweight.Handler) {
	var p event.TargetWeightFillPayload
	ambOK(t, event.DecodeStrict(f.clean.Payload, &p))
	missing, staged := f.twin(t), f.twin(t)
	ids := slices.Clone(f.ids)
	i := slices.IndexFunc(ids, func(id string) bool { return id != p.ClientOrderID })
	missing.ExpectUncounted(slices.Delete(ids, i, i+1))
	staged.ExpectUncounted(f.ids)
	ambOK(t, staged.StageFillIndex(p))
	for _, id := range f.ids {
		o, ok := actual.MomentumOrder(id)
		other, present := staged.MomentumOrder(id)
		if !ok || !o.Venue || o.Terminal || o.Filled != 0 || len(o.Fills) != 0 || actual.GateFilled(id) != 0 || !present || !reflect.DeepEqual(*o, *other) {
			t.Fatalf("wrong naming or credit for %s", id)
		}
	}
	if targetweight.SameState(actual, missing) || targetweight.SameState(actual, staged) || !targetweight.SameBooksBesideNames(staged, actual) {
		t.Fatal("missed absent name or isolated fill index change")
	}
}
