package targetweight_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// A normal bar makes the real handler's approval guard observable without
// putting an extra input in a startup stream (ADR 0027, amended 2026-10-17,
// and ADR 0030 §1).
func TestStateWriterForwardsAwaitApproval(t *testing.T) {
	h, s := newHandler(t)
	var seen []targetweight.StateResult
	w := targetweight.WithAccountState(h, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
		seen = append(seen, r)
		return startPayload(r.Input), nil
	})
	writer, ok := any(w).(journal.AccountStateWriter)
	if !ok {
		t.Fatal("outer handler must opt in before configuration")
	}
	writer.WritesAccountState()
	w.AwaitApproval()
	at := sessionEnd(0)
	opening := s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", at, testConfiguration())
	if out, err := w.Apply(t.Context(), opening); err != nil || len(out) != 0 || len(seen) != 0 {
		t.Fatalf("opening: %v, %d decisions, %d builds", err, len(out), len(seen))
	}
	in := s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, "bar", at, bar(100, at))
	out, err := w.Apply(t.Context(), in)
	if err == nil || !strings.Contains(err.Error(), "arrived before the owner's approval") {
		t.Errorf("intervening bar: %v, want refusal before the owner's approval", err)
	}
	if len(seen) != 1 || seen[0].Opening.ID != opening.ID || seen[0].Input.ID != in.ID ||
		!errors.Is(err, seen[0].Err) || len(seen[0].Decisions) != 0 ||
		seen[0].ApprovalDisposition != "required-approval-not-accepted" {
		t.Fatal("builder did not see the original refusal and unaccepted start")
	}
	if len(out) != 1 || out[0].Type != event.AccountStateEventType {
		t.Fatalf("want only the unaccepted state, got %d emissions", len(out))
	}
}

func startPayload(in event.Envelope) event.AccountStatePayload {
	p := event.AccountStatePayload{AccountID: "joint", StrategyID: "boost", InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Sales: []event.StateSale{}, PendingCash: []event.StatePendingCash{},
		Strategy: event.StateStrategy{Boost: &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}},
		Standing: []event.StateStanding{{AccountID: "joint", State: "normal", MarginLevel: "clear",
			ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{},
			ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}}}
	for _, basis := range []string{"cumulative", "daily", "gate"} {
		p.Book = append(p.Book, event.StateBook{Basis: basis, Positions: []event.StatePosition{},
			InterveningCashlessSnapshotIDs: []string{},
			FillsThroughBasis:              []event.StateFillReference{}, WindowFills: []event.StateFillReference{}})
	}
	return p
}

// Exercise the entry point in the domain suite as well as in the driver.
// Construction cannot turn a refusal into a success (ADR 0030 §§1, 3).
func TestStateWriterApprovalResult(t *testing.T) {
	for _, tc := range []string{"accepted", "unaccepted", "dry", "build error", "joined build error", "invalid state", "fatal"} {
		t.Run(tc, func(t *testing.T) {
			h, s := newHandler(t)
			// A fresh run may already require approval when the writer wraps it
			// (ADR 0027, amended 2026-10-17; ADR 0030 §2).
			armedBeforeWrap := tc == "accepted" || tc == "unaccepted"
			if armedBeforeWrap {
				h.AwaitApproval()
			}
			at := sessionEnd(0)
			opening := s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", at, testConfiguration())
			failBuild := tc == "build error" || tc == "joined build error"
			refuse := tc == "unaccepted" || failBuild
			var in event.Envelope
			switch tc {
			case "dry":
				in = s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, "bar", at, bar(100, at))
			case "fatal":
				in = s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "observation", at, struct{}{})
			default:
				in = s.envelope(t, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", at, approval(true))
				if refuse {
					in.ConfigurationHash = event.HashPayload([]byte("different"))
				}
			}
			buildErr := errors.New("synthetic construction failure")
			// An independent sentinel beside the builder's failure keeps its
			// identity when the processing-failure classification is hidden
			// (ADR 0030 §3).
			independent := errors.New("synthetic independent cause")
			if tc == "joined build error" {
				buildErr = errors.Join(buildErr, independent, &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New("builder failed")})
			}
			var applied error
			builds := 0
			w := targetweight.WithAccountState(h, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
				builds++
				applied = r.Err
				if failBuild {
					return event.AccountStatePayload{}, buildErr
				}
				if tc == "invalid state" {
					return event.AccountStatePayload{}, nil
				}
				p := startPayload(r.Input)
				// The builder cannot grant approval or choose either approval ID (ADR 0030 §§1–2).
				r.ApprovalDisposition = "accepted"
				p.Start = &event.StateStart{ApprovalDisposition: r.ApprovalDisposition, AcceptedApprovalID: new("wrong-id")}
				p.Standing[0].AcceptedApprovalID = new("wrong-id")
				return p, nil
			})
			if !armedBeforeWrap && tc != "dry" {
				w.AwaitApproval()
			}
			if _, err := w.Apply(t.Context(), opening); err != nil {
				t.Fatal(err)
			}
			out, err := w.Apply(t.Context(), in)
			if tc == "fatal" {
				var failure *event.ProcessingFailedError
				if !errors.As(err, &failure) || !failure.Refused || !strings.Contains(err.Error(), "before the owner's approval") ||
					builds != 0 || len(out) != 1 || out[0].Type != event.InputRefusedEventType {
					t.Fatalf("stopping refusal: %v, %d builds, %d decisions", err, builds, len(out))
				}
				return
			}
			if builds != 1 {
				t.Fatalf("got %d builds, want one", builds)
			}
			if refuse {
				if applied == nil || !strings.Contains(applied.Error(), "belongs to another configuration") || !errors.Is(err, applied) {
					t.Fatalf("lost original approval refusal: %v", err)
				}
			} else if applied != nil {
				t.Fatalf("unexpected application error: %v", applied)
			}
			switch tc {
			case "joined build error":
				var failed *event.ProcessingFailedError
				if len(out) != 0 || errors.As(err, &failed) || !strings.Contains(err.Error(), buildErr.Error()) || !errors.Is(err, independent) {
					t.Fatalf("construction failure changed the refusal or lost its cause: %v", err)
				}
			case "build error":
				if len(out) != 0 || !errors.Is(err, buildErr) || !strings.Contains(err.Error(), "build account state") {
					t.Fatalf("missing construction failure: %v", err)
				}
			case "invalid state":
				if len(out) != 0 || err == nil || !strings.Contains(err.Error(), "account state.account_id") {
					t.Fatalf("missing state validation failure: %v", err)
				}
			default:
				if !errors.Is(err, applied) || len(out) != 1 {
					t.Fatalf("state writer returned %d decisions, %v", len(out), err)
				}
				state, decodeErr := event.DecodeAccountState(out[0].Payload, out[0].SchemaVersion)
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				want := tc
				if tc == "unaccepted" {
					want = "required-approval-not-accepted"
				}
				if state.Start == nil || state.Start.ApprovalDisposition != want {
					t.Fatalf("start = %+v, want %s", state.Start, want)
				}
				if tc == "accepted" && (state.Start.AcceptedApprovalID == nil || *state.Start.AcceptedApprovalID != in.ID) {
					t.Fatal("approval ID must name the input")
				}
			}
		})
	}
}

type countingStateHandler struct {
	*targetweight.Handler
	calls    int
	startErr error
}

func (h *countingStateHandler) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	h.calls++
	if in.Sequence == 2 && h.startErr != nil {
		return nil, h.startErr
	}
	return h.Handler.Apply(ctx, in)
}

// If input 2 leaves no usable starting state, the writer refuses every
// later input before it reaches the handler, even an approval the handler
// would accept (ADR 0030 §§2–3). A successful dry start lets the run continue.
func TestStateWriterRefusesAfterNoUsableStart(t *testing.T) {
	for _, tc := range []string{
		"armed bar then approval", "refused approval then bar", "dry then mark",
		"build failure then approval", "stamp failure then approval",
		"dry build failure", "accepted build failure", "accepted stamp failure",
		"refused snapshot then approval", "ambiguous fill then approval",
		"dry counted fill failure", "dry snapshot refusal by type",
	} {
		t.Run(tc, func(t *testing.T) {
			h, s := newHandler(t)
			inner := &countingStateHandler{Handler: h}
			buildErr := errors.New("synthetic construction failure")
			builds := 0
			var wantDisposition string
			w := targetweight.WithAccountState(inner, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
				builds++
				if r.Input.Sequence == 2 {
					if wantDisposition != "" && (r.Err != nil || r.ApprovalDisposition != wantDisposition) {
						t.Fatalf("want %s start, got %q, %v", wantDisposition, r.ApprovalDisposition, r.Err)
					}
					switch tc {
					case "build failure then approval", "dry build failure", "accepted build failure":
						return event.AccountStatePayload{}, buildErr
					case "stamp failure then approval", "accepted stamp failure":
						return event.AccountStatePayload{}, nil
					}
				}
				p := startPayload(r.Input)
				if r.Input.Sequence > 2 {
					p.PreviousStateID = new(fmt.Sprintf("account-state:%d", r.Input.Sequence-1))
				}
				return p, nil
			})
			at := sessionEnd(0)
			opening := s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", at, testConfiguration())
			var start, later event.Envelope
			switch tc {
			case "dry counted fill failure", "dry snapshot refusal by type":
				if tc == "dry counted fill failure" {
					start = s.envelope(t, event.FillEventType, event.FillSchemaVersion, "fill", at, struct{}{})
					inner.startErr = &event.ProcessingFailedError{InputID: start.ID, InputType: start.Type, Err: errors.New("failed after counting fill")}
				} else {
					start = s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "observation", at, struct{}{})
					inner.startErr = errors.New("snapshot refused")
				}
				later = s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, "bar", at, bar(100, at))
			case "refused approval then bar", "accepted build failure", "accepted stamp failure":
				start = s.envelope(t, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", at, approval(true))
				if tc == "refused approval then bar" {
					start.ConfigurationHash = event.HashPayload([]byte("different"))
				} else {
					w.AwaitApproval()
					wantDisposition = "accepted"
				}
				later = s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, "bar", at, bar(100, at))
			case "dry then mark", "dry build failure":
				wantDisposition = "dry"
				start = s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, "bar", at, bar(100, at))
				later = s.envelope(t, event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, "mark", at,
					event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: 100, Source: event.AdapterIBKR})
			default:
				w.AwaitApproval()
				switch tc {
				case "refused snapshot then approval":
					start = s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "observation", at, struct{}{})
				case "ambiguous fill then approval":
					start = s.envelope(t, event.FillEventType, event.FillSchemaVersion, "fill", at,
						ambiguousReport("order", ambiguities(event.FillEventType)["nested repeat"].ext))
				default:
					start = s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, "bar", at, bar(100, at))
				}
				later = s.envelope(t, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", at, approval(true))
			}
			if _, err := w.Apply(t.Context(), opening); err != nil {
				t.Fatal(err)
			}
			out, err := w.Apply(t.Context(), start)
			wantBuilds := 1
			switch tc {
			case "dry counted fill failure", "dry snapshot refusal by type":
				wantBuilds = 0
				if !errors.Is(err, inner.startErr) || len(out) != 0 {
					t.Fatalf("want original error and no state, got %v, %d emissions", err, len(out))
				}
			case "refused snapshot then approval", "ambiguous fill then approval":
				wantBuilds = 0
				var failure *event.ProcessingFailedError
				if !errors.As(err, &failure) || !failure.Refused || len(out) != 1 || out[0].Type != event.InputRefusedEventType {
					t.Fatalf("want stopping refusal and only its mark, got %v, %d emissions", err, len(out))
				}
			case "build failure then approval", "dry build failure", "accepted build failure":
				if len(out) != 0 || !errors.Is(err, buildErr) {
					t.Fatalf("want build failure and no state, got %v, %d emissions", err, len(out))
				}
			case "stamp failure then approval", "accepted stamp failure":
				if len(out) != 0 || err == nil || !strings.Contains(err.Error(), "account state.account_id") {
					t.Fatalf("want stamp failure and no state, got %v, %d emissions", err, len(out))
				}
			default:
				if len(out) == 0 || out[len(out)-1].Type != event.AccountStateEventType || (tc == "dry then mark") != (err == nil) {
					t.Fatalf("start: %v, %d emissions", err, len(out))
				}
			}
			if inner.calls != 2 || builds != wantBuilds {
				t.Fatalf("configuration and start: %d handler calls, %d builds, want 2 calls and %d builds", inner.calls, builds, wantBuilds)
			}
			out, err = w.Apply(t.Context(), later)
			if tc == "dry then mark" {
				if err != nil || inner.calls != 3 || builds != 2 || len(out) == 0 || out[len(out)-1].Type != event.AccountStateEventType {
					t.Fatalf("after a dry start: %v, %d handler calls, %d builds, %d emissions", err, inner.calls, builds, len(out))
				}
				return
			}
			if inner.calls != 2 {
				t.Errorf("additional handler calls after an unusable start = %d, want zero", inner.calls-2)
			}
			var failed *event.ProcessingFailedError
			if err == nil || errors.As(err, &failed) || !strings.Contains(err.Error(), "follows a start that left this run with no usable starting state") ||
				!strings.Contains(err.Error(), later.ID) || builds != wantBuilds || len(out) != 0 {
				t.Fatalf("later input: %v, %d builds, %d emissions; want a refusal before the handler with no state", err, builds, len(out))
			}
		})
	}
}
