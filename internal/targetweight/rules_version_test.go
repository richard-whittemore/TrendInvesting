package targetweight_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// TestRulesVersionDeclaresTheVersion2ConfigurationBreak pins ADR 0016's
// same-rules-version replay guarantee: the handler refuses a version-1
// configuration envelope (ADR 0015), so a journal written under rules 1.0.0
// cannot replay under this build and the build must not claim 1.0.0.
func TestRulesVersionDeclaresTheVersion2ConfigurationBreak(t *testing.T) {
	t.Parallel()

	if targetweight.BoostRulesVersion == "1.0.0" {
		t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.0.0 once the configuration schema moved to version 2", targetweight.BoostRulesVersion)
	}
}

// TestRulesVersionDeclaresTheGlidePath pins ADR 0016's same-rules-version
// replay guarantee for the glide path: configuration schema version 3 and
// targets.decided version 3 change every momentum decision, so a journal
// written under rules 1.1.0 cannot replay under this build and the build
// must not claim 1.1.0 or earlier.
func TestRulesVersionDeclaresTheGlidePath(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.1.0 once momentum decisions carry the glide path", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheVersion2BarBreak pins the same guarantee for the
// bar input: the handler reads market.bar.completed version 2 and its split-
// and dividend-adjusted close, refusing version 1, so a journal written under
// rules 1.2.0 (the glide path on version-1 bars) cannot replay under this
// build and the build must not claim 1.2.0 or earlier.
func TestRulesVersionDeclaresTheVersion2BarBreak(t *testing.T) {
	t.Parallel()

	for _, old := range []string{"1.0.0", "1.1.0", "1.2.0"} {
		if targetweight.BoostRulesVersion == old {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.2.0 once the handler reads bar version 2 and the adjusted close", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresMinimumLot pins ADR 0016's same-rules-version
// replay guarantee for D7-L: configuration schema version 4 and
// targets.decided version 4 change which names a momentum decision holds, so
// a journal written under rules 1.3.0 (bar version 2, before the minimum
// lot) cannot replay under this build and the build must not claim 1.3.0 or
// earlier.
func TestRulesVersionDeclaresMinimumLot(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.3.0 once momentum decisions apply D7-L", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheVersion5ConfigurationBreak: the configuration
// schema moved to version 5 (the margin-cushion thresholds and
// MaxSnapshotAge) and the gate gained the kill switch, the broker-sized sells
// and the sale back to 98%, so a journal written under rules 1.4.0 cannot
// replay under this build.
func TestRulesVersionDeclaresTheVersion5ConfigurationBreak(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.4.0 once the configuration schema moved to version 5", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheDeclaredUniverseInput pins ADR 0016's
// same-rules-version replay guarantee for the declared universe input:
// configuration schema version 6 is required and version 5 refused (ADR
// 0015), and a decision session whose ranked members sent neither a bar nor
// a history is withheld where it was decided, so a journal written under
// rules 1.5.0 cannot replay under this build and the build must not claim
// 1.5.0 or earlier.
func TestRulesVersionDeclaresTheDeclaredUniverseInput(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.5.0 once the configuration declares the universe input", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheDryRunSyntheticReports pins ADR 0016's
// same-rules-version replay guarantee for dry-run: a dry-run momentum run
// records a synthetic terminal report (execution.order.lifecycle version 3)
// for each order it releases and plans its buys at the same close, where an
// earlier build waited and withheld later months as rebalance-in-progress, so a
// dry-run journal written under rules 1.10.0 or earlier cannot replay under
// this build and the build must not claim 1.10.0 or earlier (ADR 0026, point
// 3, "Mode", amended 2026-10-17).
func TestRulesVersionDeclaresTheDryRunSyntheticReports(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.10.0 once a dry-run records synthetic terminal reports", targetweight.BoostRulesVersion)
		}
	}
}

// TestHandlerRefusesAVersion5Configuration: version 5 has no universe input,
// so a momentum run cannot know which input shape it reads from a version-5
// configuration; the handler refuses it rather than inferring the shape (ADR
// 0015).
func TestHandlerRefusesAVersion5Configuration(t *testing.T) {
	t.Parallel()

	cfg := momentumConfiguration()
	h, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: closeOf("2025-01-02")})
	if err != nil {
		t.Fatal(err)
	}
	s := &stream{hash: h.ConfigurationHash()}
	mustRefuse(t, h, s.envelope(t, event.TargetWeightConfigurationEventType, 5, "configuration", closeOf("2025-01-02"), cfg), "schema version 5")
}

// TestRulesVersionDeclaresTheHalfCentLimitMatch pins ADR 0016's
// same-rules-version replay guarantee for the gate's lifecycle match: a
// report on a released order whose limit is within half a cent of the order's
// (event.SameLimitPrice) is read where rules 1.6.0 refused it unless the two
// were bit-equal, so a journal holding such a report decides differently and
// the build must not claim 1.6.0 or earlier.
func TestRulesVersionDeclaresTheHalfCentLimitMatch(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.6.0 once the gate matches a lifecycle report's limit within half a cent", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresReconciliation: the handler reads
// account.reconciliation, market.corporate-action and
// operator.alert.acknowledged, and a reconciliation degrades or halts the
// account, so a journal written under this build cannot replay under an
// earlier rules version, which refuses those inputs. 1.8.0 is the lifecycle
// match's, so this build must be above 1.8.0; 1.9.0 is this change's own
// version (ADR 0016: each rules change takes its own version).
func TestRulesVersionDeclaresReconciliation(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.9.0 or later once a reconciliation moves the engine state", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheOwnersClearance pins ADR 0016's
// same-rules-version replay guarantee for the owner's clearance and the
// kill switch's time order: a momentum run reads operator.rebalance.cleared
// and ends a rebalance in progress (ADR 0026, point 5), and the gate refuses
// a kill switch stating a time earlier than the last one it applied (ADR
// 0019, amendment of 2026-10-17), so the build must not claim a version a
// journal written without those rules carries. 1.10.0 was reserved for
// these rules but 1.11.0 (dry-run synthetic reports) landed first, so this
// one is 1.12.0.
func TestRulesVersionDeclaresTheOwnersClearance(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.11.0 once a momentum run reads the owner's clearance of a rebalance in progress and the gate orders kill switches by their stated time", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheUnlabelledNamePicked pins ADR 0016's
// same-rules-version replay guarantee for names with no sector label: a
// momentum decision ranks and picks such a name uncapped, as the backtest
// did, where rules 1.12.0 and earlier left it out as no-sector (ADR 0026
// point 8, the owner's decision of 2026-10-18), so a journal holding an
// unlabelled name in the book's reach decides differently and the build
// must not claim 1.12.0 or earlier.
func TestRulesVersionDeclaresTheUnlabelledNamePicked(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.12.0 once a momentum decision picks a name with no sector label", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheHeldNameScoredAcrossItsGap pins ADR 0016's
// same-rules-version replay guarantee for a held name whose window has a
// gap: a momentum decision scores it across the gap as the backtest did,
// keeps BacktestHistorySessions sessions of closes, and records each gap's
// sessions (ADR 0026 point 5, amended 2026-10-18, the owner's decision),
// where rules 1.13.0 and earlier left a held name out as short-history and
// sold it, so the build must not claim 1.13.0 or earlier.
func TestRulesVersionDeclaresTheHeldNameScoredAcrossItsGap(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.14.0 once a momentum decision scores a held name across its gap", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheReplanAfterARefusal pins ADR 0016's
// same-rules-version replay guarantee for Boost's re-plan: after a refusal
// that leaves the engine Normal, the next decision plans the difference to
// the target in force though the target is unchanged (ADR 0026, point 2,
// "Boost", amended 2026-10-18), so a journal holding such a refusal decides
// differently under an earlier rules version. 1.15.0 is the held-name gap
// rule, so this one is 1.16.0.
func TestRulesVersionDeclaresTheReplanAfterARefusal(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.15.0 once Boost re-plans a refused order at the next decision", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheHeldNameKeptOneLotShort pins ADR 0016's
// same-rules-version replay guarantee for D7-L's held-name exception: a
// held pick whose one share exceeds its target keeps its holding, place and
// weight, with no order, where earlier versions skipped it and sold it in
// full (ADR 0026, point 2, "D7-L", amended 2026-10-18), so a journal holding
// such a name decides differently and the build must not claim 1.16.0 or
// earlier.
func TestRulesVersionDeclaresTheHeldNameKeptOneLotShort(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.16.0 once D7-L keeps a held name one lot short", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheReplanAfterAPartFill pins ADR 0016's
// same-rules-version replay guarantee for a Boost order that ends with shares
// unfilled, and for a session with no SPY bar: the next decided session plans
// the remaining difference to the target in force, as after a refusal, and a
// gap is skipped rather than withholding every later session (ADR 0026,
// points 2 "Boost" and 5, amended 2026-10-18), so a journal holding either
// decides differently and the build must not claim 1.17.0 or earlier.
func TestRulesVersionDeclaresTheReplanAfterAPartFill(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.17.0 once Boost re-plans an unfilled remainder and skips a missing bar", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresThePostCloseReadingInputs pins ADR 0016's
// same-rules-version replay guarantee for the inputs the IBKR adapter writes
// under the owner's decision of 2026-10-18 (ADR 0019, ADR 0026 point 1,
// amended): account.broker.snapshot version 2 and market.mark.recorded
// version 2, which a 1.18.0 build refuses, so a journal holding either does
// not replay under 1.18.0 and the build must not claim it or earlier.
func TestRulesVersionDeclaresThePostCloseReadingInputs(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.18.0 once the handler reads broker snapshot and mark version 2", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheCloseSnapshotCheck pins ADR 0016's
// same-rules-version replay guarantee for the close-snapshot check (ADR
// 0019, amended 2026-10-21): an account snapshot whose holdings the book and
// the fills journalled since it do not explain degrades the account, where
// 1.19.0 took it as the book, so a journal holding one decides differently
// and the build must not claim 1.19.0 or earlier.
func TestRulesVersionDeclaresTheCloseSnapshotCheck(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0", "1.19.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.19.0 once a close snapshot no fill explains degrades the account", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheDryRunBoostSyntheticReports pins ADR 0016's
// same-rules-version replay guarantee for a dry-run Boost run's synthetic
// terminal reports (ADR 0026, point 3, "Mode", amended 2026-10-22): each
// order it releases is ended at its release, so a later exit is sized with
// no sell of its own working, where 1.21.0 counted every unsent sell as
// still being sold. A dry-run Boost journal decides differently, so the
// build must not claim 1.21.0 or earlier.
func TestRulesVersionDeclaresTheDryRunBoostSyntheticReports(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0", "1.19.0", "1.20.0", "1.21.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.21.0 once a dry-run Boost run ends each unsent release with a synthetic report", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheRetiredOrder pins ADR 0016's
// same-rules-version replay guarantee for a retired order (the owner's
// decision of 2026-10-22; ADR 0026, point 2, "Boost", amended 2026-10-22):
// an execution.order.retired ends a released order no venue received with
// nothing filled, so Boost re-plans it and a momentum rebalance completes,
// where 1.22.0 refused the input and kept the order working. A journal
// holding one decides differently, so the build must not claim 1.22.0 or
// earlier.
func TestRulesVersionDeclaresTheRetiredOrder(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0", "1.19.0", "1.20.0", "1.21.0", "1.22.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.22.0 once a retired order is read", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheNamedLiveSale pins ADR 0016's
// same-rules-version replay guarantee for the run's own live sale back to
// 98% (ADR 0026, point 2, "Boost", and point 5, amended 2026-10-22): each
// Boost decision records it, at decision schema version 8, whether or not a
// venue has named it and whether or not part of it has filled, and a run
// restarted from the decision reads the venue's later reports on it, where
// 1.23.0 recorded no such sale and refused those reports. A journal holding
// one decides differently, so the build must not claim 1.23.0 or earlier.
func TestRulesVersionDeclaresTheNamedLiveSale(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0", "1.19.0", "1.20.0", "1.21.0", "1.22.0", "1.23.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.23.0 once a decision records a live sale a venue named", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheEndedSale pins ADR 0016's same-rules-version
// replay guarantee for the run's own sale back to 98% once it has ended or
// filled in full (ADR 0022; ADR 0026, point 5): each Boost decision records
// it, at decision schema version 9, with its end and executions under its
// venue order ID, and a run restarted from the decision reads a late fill
// after its cancel, an execution sent again and a later lifecycle report on
// it, where 1.24.0 recorded the sale as spent and refused those reports. A
// journal holding one decides differently, so the build must not claim
// 1.24.0 or earlier.
func TestRulesVersionDeclaresTheEndedSale(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0", "1.19.0", "1.20.0", "1.21.0", "1.22.0", "1.23.0", "1.24.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.24.0 once a decision records an ended sale", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheIRAApproval pins ADR 0016's same-rules-version
// replay guarantee for a momentum run's approval (ADR 0026, point 5; ADR
// 0027, amended 2026-10-17): a fresh IRA run reads operator.run.approved,
// and one approved with a rebalance in progress withholds every decision as
// rebalance-in-progress until the owner clears it, where 1.25.0 refused the
// input. A journal holding one decides differently, so the build must not
// claim 1.25.0 or earlier.
func TestRulesVersionDeclaresTheIRAApproval(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0", "1.19.0", "1.20.0", "1.21.0", "1.22.0", "1.23.0", "1.24.0", "1.25.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.25.0 once a momentum run reads its approval", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheRecordedApprovalAcceptance pins ADR 0016's
// same-rules-version replay guarantee for the record a momentum run makes
// of the approval it accepted (strategy.run.approval-accepted; ADR 0027,
// note of 2026-10-28), which 1.26.0 did not record. A journal holding one
// decides differently, so the build must not claim 1.26.0 or earlier.
func TestRulesVersionDeclaresTheRecordedApprovalAcceptance(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.8.0", "1.9.0", "1.10.0", "1.11.0", "1.12.0", "1.13.0", "1.14.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0", "1.19.0", "1.20.0", "1.21.0", "1.22.0", "1.23.0", "1.24.0", "1.25.0", "1.26.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want a version above 1.26.0 once a momentum run records the approval it accepted", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheContractMark pins ADR 0016's same-rules-version
// replay guarantee for market.mark.recorded version 3, the mark with the IBKR
// contract the IRA's adapter resolved for it (ADR 0026 point 3), which rules
// 1.27.0 refused: a journal holding one decides differently under 1.27.0, so
// the build must not claim it.
func TestRulesVersionDeclaresTheContractMark(t *testing.T) {
	t.Parallel()

	if targetweight.BoostRulesVersion == "1.27.0" {
		t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.28.0 or later once a version-3 mark is read", targetweight.BoostRulesVersion)
	}
}

// TestRulesVersionDeclaresPerOrderCommissionBooking pins ADR 0016's
// same-rules-version replay guarantee for booking an order's commission
// rounded once over its fills (ADR 0019, amended 2026-12-02): a journal
// holding an order whose fills' sub-cent commissions round differently fill
// by fill reconciles differently under 1.31.0, so the build must not claim
// it.
func TestRulesVersionDeclaresPerOrderCommissionBooking(t *testing.T) {
	t.Parallel()

	if targetweight.BoostRulesVersion == "1.31.0" {
		t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.32.0 or later once commissions are booked per order", targetweight.BoostRulesVersion)
	}
}

// TestRulesVersionDeclaresCostsExplainCash pins ADR 0016's
// same-rules-version replay guarantee for the Flex reader's costs (ADR 0019,
// amended 2026-12-04): a journal holding an account.cost input reconciles
// differently from one that cannot read it, and 1.32.0 refuses the input, so
// the build must not claim 1.32.0 or earlier.
func TestRulesVersionDeclaresCostsExplainCash(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.31.0", "1.32.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.33.0 or later once costs explain cash", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresDayOnlyCostPlacement pins ADR 0016's
// same-rules-version replay guarantee for the placement of a cost IBKR
// dates by day alone (ADR 0019, amended 2026-12-04, "A cost dated by day
// alone"): a journal holding one on the day of a book stamped at its reading
// time reconciles differently under 1.33.0, which took it as in that book.
func TestRulesVersionDeclaresDayOnlyCostPlacement(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.32.0", "1.33.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.34.0 or later once a day-only cost counts after a same-day read-time book", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheOrderScope pins ADR 0016's same-rules-version
// replay guarantee for an incident's order scope (ADR 0019, amended
// 2026-09-24, "An affected order freezes its instrument"): this build reads
// operator.run.approved version 7 and a recorded strategy.engine.state
// naming orders, both of which 1.34.0 refused, and freezes every instrument
// while an order is named, so a journal holding either decides differently
// and the build must not claim 1.34.0 or earlier.
func TestRulesVersionDeclaresTheOrderScope(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.33.0", "1.34.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.35.0 or later once an incident's order scope survives a restart", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheMarginReading pins ADR 0016's same-rules-version
// replay guarantee for the intraday margin reading (ADR 0026, point 6, note
// of 2026-12-15): this build reads account.margin.reading version 1, which
// 1.35.0 refused, so a journal holding one cannot replay under 1.35.0 and
// the build must not claim it.
func TestRulesVersionDeclaresTheMarginReading(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.34.0", "1.35.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.36.0 or later once the margin alarm reads intraday readings", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheIRANetsWorkingSells pins ADR 0016's
// same-rules-version replay guarantee for the IRA's working sells (ADR 0026,
// point 2.5, clarified 2026-12-15): a journal where a sell the owner placed by
// hand or cleared is counted at a month-end sizes that month's sell
// differently under 1.36.0, which counted none, so the build must not claim
// 1.36.0 or earlier.
func TestRulesVersionDeclaresTheIRANetsWorkingSells(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.35.0", "1.36.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.37.0 or later once the IRA's sells are netted of working sells", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheOrdersInstruments pins ADR 0016's
// same-rules-version replay guarantee for the instruments of an incident's
// orders (ADR 0019, amended 2026-09-24, "An affected order freezes its
// instrument"): this build reads operator.run.approved version 8 and
// strategy.engine.state version 3, both of which 1.37.0 refused, and freezes
// only a named order's own instrument, so it must not claim 1.37.0 or
// earlier.
func TestRulesVersionDeclaresTheOrdersInstruments(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.35.0", "1.36.0", "1.37.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.38.0 or later once an order freezes only its instrument", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheJointAccountsCash pins ADR 0016's
// same-rules-version replay guarantee for the joint account's cash: a Boost
// run reads account.snapshot version 4, which 1.38.0 refused, and compares
// its total cash (ADR 0019), so the build must not claim 1.38.0 or earlier.
func TestRulesVersionDeclaresTheJointAccountsCash(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.36.0", "1.37.0", "1.38.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.39.0 or later once Boost compares cash", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheMarginSalesSnapshot pins ADR 0016's
// same-rules-version replay guarantee for a margin-alarm sale withheld as
// stale (ADR 0019, amended 2026-12-15): a journal where the next snapshot was
// read before the alarm's reading released that sale under 1.39.0 and holds
// it here, so the build must not claim 1.39.0 or earlier.
func TestRulesVersionDeclaresTheMarginSalesSnapshot(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.37.0", "1.38.0", "1.39.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.40.0 or later once a stale margin sale waits for a snapshot read at or after the alarm's reading", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheSharedCashSum pins ADR 0016's
// same-rules-version replay guarantee for the buys' cash check (ADR 0026,
// point 2, "Scaling"): the gate compares the committed sum with the starting
// cash, where 1.40.0 counted the cash down, and a scaled whole-share basket
// is trimmed until that sum fits, so the build must not claim 1.40.0 or
// earlier.
func TestRulesVersionDeclaresTheSharedCashSum(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.38.0", "1.39.0", "1.40.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.41.0 or later once the buys' fit and the gate share one sum", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheRefusedReportsOrders pins ADR 0016's
// same-rules-version replay guarantee for the retirement of an order a
// refused venue report names (ADR 0026, point 2, "Boost", amended
// 2026-10-22): 1.41.0 read it and this build refuses it, so the build must
// not claim 1.41.0 or earlier.
func TestRulesVersionDeclaresTheRefusedReportsOrders(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.39.0", "1.40.0", "1.41.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.42.0 or later once a refused venue report stops its order's retirement", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheRefusedReports pins ADR 0016's
// same-rules-version replay guarantee for a venue report the run refuses
// (strategy.input.refused): a journal holding one has no record of the
// refusal under 1.42.0 and one here, so the build must not claim 1.42.0 or
// earlier.
func TestRulesVersionDeclaresTheRefusedReports(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.40.0", "1.41.0", "1.42.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.43.0 or later once a refused venue report is recorded", targetweight.BoostRulesVersion)
		}
	}
}

// TestRulesVersionDeclaresTheProcessingFailures pins ADR 0016's
// same-rules-version replay guarantee for a report the run counted before it
// failed (strategy.input.refused version 2): 1.43.0 recorded it as refused, so
// the build must not claim 1.43.0 or earlier.
func TestRulesVersionDeclaresTheProcessingFailures(t *testing.T) {
	t.Parallel()

	for _, earlier := range []string{"1.41.0", "1.42.0", "1.43.0"} {
		if targetweight.BoostRulesVersion == earlier {
			t.Fatalf("targetweight.BoostRulesVersion = %q, want 1.44.0 or later once a processing failure is recorded apart from a refusal", targetweight.BoostRulesVersion)
		}
	}
}

// A larger working sell can change both an exit and a margin sale, so a
// journal listing it need not replay under the earlier rules (ADR 0016).
func TestRulesVersionDeclaresContradictorySellListings(t *testing.T) {
	t.Parallel()

	if targetweight.BoostRulesVersion == "1.44.0" {
		t.Fatal("want 1.45.0 or later once a broker listing can override a sell's release or end")
	}
}

// A snapshot that leaves a balance unread or states it twice is now refused
// or read as unread where 1.45.0 read it as stated, so a journal holding one
// need not replay under the earlier rules (ADR 0016).
func TestRulesVersionDeclaresUnreadableBalances(t *testing.T) {
	t.Parallel()

	if targetweight.BoostRulesVersion == "1.45.0" {
		t.Fatal("want 1.46.0 or later once an unstated or repeated balance is no longer read as stated")
	}
}

// A momentum retirement of an order an accepted IRA broker snapshot listed
// is now refused, and a snapshot listing a retired order is refused, where
// 1.46.0 read both, so a journal holding either need not replay under the
// earlier rules (ADR 0016; ADR 0026, point 2, note of 2026-12-24).
func TestRulesVersionDeclaresMomentumListingRefusal(t *testing.T) {
	t.Parallel()

	if targetweight.BoostRulesVersion == "1.46.0" {
		t.Fatal("want 1.47.0 or later once an IRA listing stops a momentum retirement")
	}
}

// A Boost broker snapshot that lists an order already retired as never sent
// is now refused, where 1.50.0 read it and named the order, so a journal
// holding a retirement and a later listing of that order need not replay
// under the earlier rules (ADR 0016; ADR 0026, note of 2026-12-26).
func TestRulesVersionDeclaresBoostListingRefusal(t *testing.T) {
	t.Parallel()

	if !rulesAtLeast(t, targetweight.BoostRulesVersion, "1.53.0") {
		t.Fatalf("BoostRulesVersion = %s, want 1.53.0 or later once a joint listing of a retired order stops a Boost run", targetweight.BoostRulesVersion)
	}
}

// rulesAtLeast reports whether rules version got is want or later, read as
// major.minor.patch numbers, never as text.
func rulesAtLeast(t *testing.T, got, want string) bool {
	t.Helper()
	parse := func(v string) [3]int {
		var n [3]int
		parts := strings.Split(v, ".")
		if len(parts) != 3 {
			t.Fatalf("rules version %q is not major.minor.patch", v)
		}
		for i, part := range parts {
			x, err := strconv.Atoi(part)
			if err != nil || x < 0 {
				t.Fatalf("rules version %q is not major.minor.patch", v)
			}
			n[i] = x
		}
		return n
	}
	g, w := parse(got), parse(want)
	for i := range g {
		if g[i] != w[i] {
			return g[i] > w[i]
		}
	}
	return true
}
