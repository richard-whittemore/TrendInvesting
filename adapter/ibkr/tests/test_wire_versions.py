"""The adapter's wire constants agree with Go (ADR 0015).

The event pairs in adapter/marketdata/kinds.py, the loop's envelope version
and the Flex dividend file record are checked against the Go source.
Event types written in place are not compared. A Go <Type>SchemaVersion
is the version of an ordinary whole-share payload, not the newest one,
so every pair names the exact Go constant it means.
"""
import ast
import re
import sys
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(REPO / "adapter" / "ibkr"))

import account  # noqa: E402
import book_basis  # noqa: E402
import cli  # noqa: E402
import config  # noqa: E402
import engine_client  # noqa: E402
import engine_config  # noqa: E402
import flex  # noqa: E402
import loop  # noqa: E402
import margin_reading  # noqa: E402
import quantities  # noqa: E402
import relay  # noqa: E402
import reports  # noqa: E402
import snapshot  # noqa: E402
import verdict_record  # noqa: E402
from wire import kinds  # noqa: E402

CONST = re.compile(r'^(?:const\s+|\t)(\w+)(?:[ \t]+\w+)?[ \t]+=[ \t]+(?:"([^"]*)"|(\d+))[ \t]*(?://.*)?$', re.M)

# kinds.py's name: the Go event type and version constants it stands for.
PAIRS = {
    "CALENDAR": ("SessionCalendarEventType", "SessionCalendarSchemaVersion"),
    "UNIVERSE": ("UniverseSnapshotEventType", "UniverseSnapshotSchemaVersion"),
    "BAR": ("CompletedBarEventType", "CompletedBarAdjustedVersion"),
    "SESSION_CLOSED": ("SessionClosedEventType", "SessionClosedSchemaVersion"),
    "HISTORY": ("CloseHistoryEventType", "CloseHistorySchemaVersion"),
    "RETRACTED": ("SessionRetractedEventType", "SessionRetractedSchemaVersion"),
    "ACCOUNT_SNAPSHOT": ("AccountSnapshotEventType", "AccountSnapshotPositionsVersion"),
    "ACCOUNT_SNAPSHOT_FRACTIONAL_POSITIONS": ("AccountSnapshotEventType", "AccountSnapshotFractionalPositionsVersion"),
    "ACCOUNT_SNAPSHOT_CASH": ("AccountSnapshotEventType", "AccountSnapshotCashVersion"),
    "ACCOUNT_SNAPSHOT_FRACTIONAL_CASH": ("AccountSnapshotEventType", "AccountSnapshotFractionalCashVersion"),
    "ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH": (
        "AccountSnapshotEventType", "AccountSnapshotFractionalUnavailableSettledCashVersion"),
    "BROKER_SNAPSHOT": ("BrokerSnapshotEventType", "BrokerSnapshotReadAtVersion"),
    "BROKER_SNAPSHOT_V1": ("BrokerSnapshotEventType", "BrokerSnapshotSchemaVersion"),
    "BROKER_SNAPSHOT_FRACTIONAL": ("BrokerSnapshotEventType", "BrokerSnapshotFractionalVersion"),
    "MARK": ("MarkRecordedEventType", "MarkRecordedEvidenceVersion"),
    "MARK_V1": ("MarkRecordedEventType", "MarkRecordedSchemaVersion"),
    "MARK_CONTRACT": ("MarkRecordedEventType", "MarkRecordedContractVersion"),
    "MARK_UNAVAILABLE": ("MarkUnavailableEventType", "MarkUnavailableSchemaVersion"),
    "RECONCILIATION": ("ReconciliationEventType", "ReconciliationSchemaVersion"),
    "RECONCILIATION_FRACTIONAL": ("ReconciliationEventType", "ReconciliationFractionalVersion"),
    "MARGIN_READING": ("MarginReadingEventType", "MarginReadingSchemaVersion"),
    "TARGET_WEIGHT_FILL": ("FillEventType", "FillTargetWeightVersion"),
    "TARGET_WEIGHT_FILL_FRACTIONAL": ("FillEventType", "FillTargetWeightFractionalVersion"),
    "ORDER_LIFECYCLE_LIMIT": ("OrderLifecycleEventType", "OrderLifecycleLimitVersion"),
    "ORDER_LIFECYCLE_FRACTIONAL": ("OrderLifecycleEventType", "OrderLifecycleFractionalVersion"),
    "ORDER_LIFECYCLE_SYNTHETIC": ("OrderLifecycleEventType", "OrderLifecycleSyntheticVersion"),
    "ORDER_LIFECYCLE_FRACTIONAL_SYNTHETIC": (
        "OrderLifecycleEventType", "OrderLifecycleFractionalSyntheticVersion"),
    "ORDER_RETIRED": ("OrderRetiredEventType", "OrderRetiredSchemaVersion"),
    "ORDER_RETIRED_FRACTIONAL": ("OrderRetiredEventType", "OrderRetiredFractionalVersion"),
    "CASH_MOVEMENT_TRANSFER": ("CashMovementEventType", "CashMovementTransferVersion"),
    "COST": ("CostEventType", "CostSchemaVersion"),
    "INPUT_REFUSED": ("InputRefusedEventType", "InputRefusedSchemaVersion"),
    "INPUT_PROCESSING_FAILED": ("InputRefusedEventType", "InputProcessingFailedVersion"),
}


def go_constants(folder):
    """Every constant in folder's Go files, tests aside, set to a plain string or whole number: name to value."""
    found = {}
    for path in sorted((REPO / folder).glob("*.go")):
        if path.name.endswith("_test.go"):
            continue
        for name, text, number in CONST.findall(path.read_text()):
            found[name] = int(number) if number else text
    return found


class WireVersionsTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.event = go_constants("internal/event")

    def test_every_pair_in_the_table_is_the_engines(self):
        pairs = {name: value for name, value in vars(kinds).items()
                 if isinstance(value, tuple) and len(value) == 2
                 and isinstance(value[0], str) and isinstance(value[1], int)}
        self.assertEqual(pairs, {name: (self.event[kind], self.event[version])
                                 for name, (kind, version) in PAIRS.items()})

    def test_account_snapshot_versions_are_named_once(self):
        self.assertEqual(book_basis.CASHLESS_SNAPSHOTS,
                         (kinds.ACCOUNT_SNAPSHOT[1], kinds.ACCOUNT_SNAPSHOT_FRACTIONAL_POSITIONS[1]))
        self.assertEqual(account.CASH_SNAPSHOT_VERSIONS,
                         (kinds.ACCOUNT_SNAPSHOT_CASH[1], kinds.ACCOUNT_SNAPSHOT_FRACTIONAL_CASH[1]))
        probe = next(a for a in cli._parser()._subparsers._group_actions[0].choices["probe"]._actions
                     if "--snapshot-version" in a.option_strings)
        self.assertEqual(tuple(probe.choices), config.CONFIGURABLE_ACCOUNT_SNAPSHOT_VERSIONS)
        self.assertEqual(probe.default, kinds.ACCOUNT_SNAPSHOT_CASH[1])

    def test_socket_sources_match_the_outbox_writers(self):
        """Each socket type belongs to the sender that stamps it (ADR 0025, point 3)."""
        self.assertEqual(loop.SOURCE, self.event["AdapterIBKR"])
        outbox = {kind for kind, _ in kinds.ADAPTER_KINDS}
        outbox.update(kinds.VENUE_REPORT_VERSIONS)
        outbox.update((snapshot.RECONCILIATION_TYPE, margin_reading.MARGIN_READING_TYPE, relay.RETIRED_TYPE))
        forwarded = {kind for kind, _ in kinds.KINDS}
        # Flex ledger entries and the engine's own refusals never travel
        # over the socket. The engine reads the Flex reader's ledger file
        # itself (ADR 0019).
        off_socket = {kinds.CASH_MOVEMENT_TRANSFER[0], kinds.COST[0], kinds.INPUT_REFUSED[0]}
        self.assertEqual({getattr(kinds, name)[0] for name in PAIRS}, outbox | forwarded | off_socket)

        source = (REPO / "cmd/engine/adapter_identity.go").read_text()
        self.assertEqual(go_constants("cmd/engine")["sourceMarketData"], kinds.SOURCE)
        table = source.split("sourceByType: map[string]string{", 1)[1].split("}", 1)[0]
        entries = re.findall(r"^\s*event\.(\w+):\s*(\S+),", table, re.M)
        self.assertEqual({self.event[name] for name, sender in entries if sender == "c.adapter"}, outbox)
        self.assertEqual({self.event[name] for name, sender in entries if sender == "sourceMarketData"}, forwarded)

    def test_the_run_approval_versions_are_the_engines(self):
        self.assertEqual(kinds.RUN_APPROVED_VERSIONS,
                         tuple(range(1, self.event["OperatorRunApprovedSchemaVersion"] + 1)))
        self.assertEqual(kinds.RUN_APPROVED_BOOK_FROM, self.event["startingBookVersion"])
        self.assertEqual(flex.FIRST_RUN_APPROVAL_VERSIONS, (3, 4, 5, 6, 7, 8))
        self.assertEqual(relay.RUN_APPROVED, self.event["OperatorRunApprovedEventType"])

    def test_the_envelope_log_and_reply_versions_are_the_engines(self):
        self.assertEqual(relay.ENVELOPE_VERSION, self.event["CurrentEnvelopeVersion"])
        self.assertEqual(engine_client.ACCEPTED_ENVELOPE_VERSIONS, (self.event["CurrentEnvelopeVersion"],))
        self.assertEqual(engine_client.ACCEPTED_SCHEMA_VERSIONS,
                         (go_constants("cmd/engine")["decisionsSchemaVersion"],))
        self.assertEqual(relay.LOG_VERSION, go_constants("internal/journal")["LogFormatVersion"])

    def test_the_loop_uses_the_shared_envelope_version(self):
        self.assertEqual(loop.ENVELOPE_VERSION, self.event["CurrentEnvelopeVersion"])
        self.assert_imported_not_defined("loop.py", "ENVELOPE_VERSION", "relay", "ENVELOPE_VERSION")

    def test_the_verdict_record_uses_the_shared_quantity_limit(self):
        self.assertEqual(verdict_record._UNITS_MAX, quantities.INT64_MAX)
        self.assert_imported_not_defined("verdict_record.py", "_UNITS_MAX", "quantities", "INT64_MAX")

    def assert_imported_not_defined(self, module, name, source_module, source_name):
        """module binds name only by importing source_name from source_module, never by its own assignment."""
        tree = ast.parse((REPO / "adapter/ibkr" / module).read_text())
        imported = [alias for node in tree.body if isinstance(node, ast.ImportFrom) and node.module == source_module
                    for alias in node.names if (alias.asname or alias.name) == name]
        self.assertEqual([alias.name for alias in imported], [source_name])
        bound = [node.lineno for node in ast.walk(tree)
                 if isinstance(node, (ast.Assign, ast.AnnAssign, ast.AugAssign))
                 for target in (node.targets if isinstance(node, ast.Assign) else [node.target])
                 for leaf in ast.walk(target) if isinstance(leaf, ast.Name) and leaf.id == name]
        self.assertEqual(bound, [], "{} assigns {} itself".format(module, name))

    def test_the_flex_dividend_record_matches_its_go_reader(self):
        self.assertEqual(flex.DIVIDEND_RECORD,
                         (self.event["flexDividendEventType"], self.event["flexDividendSchemaVersion"]))

    def test_the_release_versions_the_relay_reads_are_the_engines(self):
        # internal/event OrderReleasedVersions, the whole-share ones first,
        # then OrderReleasedFractionalVersion (ADR 0015; ADR 0026, D7-F).
        self.assertEqual(relay.RELEASED, self.event["OrderReleasedEventType"])
        source = (REPO / "internal/event/target_weight_decisions.go").read_text()
        listed = re.search(r"func OrderReleasedVersions\(\) \[\]uint32 \{\s*return \[\]uint32\{([^}]*)\}", source)
        self.assertEqual(tuple(self.event[name.strip()] for name in listed.group(1).split(",")),
                         relay.RELEASED_WHOLE_VERSIONS + (relay.RELEASED_FRACTIONAL_VERSION,))
        self.assertEqual(relay.RELEASED_FRACTIONAL_VERSION, self.event["OrderReleasedFractionalVersion"])

    def test_the_configuration_versions_and_the_quantity_scale_are_the_engines(self):
        self.assertEqual(engine_config.SCHEMA_VERSION, self.event["TargetWeightConfigurationSchemaVersion"])
        self.assertEqual(engine_config.FRACTIONAL_SCHEMA_VERSION,
                         self.event["TargetWeightConfigurationFractionalVersion"])
        self.assertEqual(quantities.SCALE, self.event["FractionalQuantityScale"])

    def test_the_relay_and_the_report_journal_share_one_set_of_names(self):
        for name in ("FILL_TYPE", "FILL_VERSION", "LIFECYCLE_TYPE", "LIFECYCLE_VERSION"):
            self.assertEqual(getattr(relay, name), getattr(reports, name), name)
        self.assertIs(relay.LIFECYCLE_TERMINAL, reports.TERMINAL)
        self.assertEqual(reports.TERMINAL, (self.event["OrderLifecycleStatusCanceled"],
                                            self.event["OrderLifecycleStatusInvalid"]))
        self.assertIs(relay.INT64_MAX, quantities.INT64_MAX)
        self.assertEqual(quantities.INT64_MAX, 9223372036854775807)

    def test_a_configuration_may_ask_for_every_snapshot_version_but_the_one_without_settled_cash(self):
        self.assertEqual(config.CONFIGURABLE_ACCOUNT_SNAPSHOT_VERSIONS, (3, 4, 6))
        self.assertEqual(set(flex.ACCOUNT_SNAPSHOT_VERSIONS) - set(config.CONFIGURABLE_ACCOUNT_SNAPSHOT_VERSIONS),
                         {kinds.ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH[1]})


if __name__ == "__main__":
    unittest.main()
