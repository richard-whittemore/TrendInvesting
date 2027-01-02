"""The inputs the data job writes: each event type with its schema version, and the source it names.

One table, read by the encoder (encode.py) that writes the stream and by
the IBKR adapter that delivers it (adapter/ibkr/delivery.py, which loads
this file by its path, installed beside it by provision.sh adapter), so
the adapter refuses any type, version or source the data job does not
write. The other events the adapter writes or reads are named here too. The
versions are Go's event constants (internal/event), ADR 0015; each line
names its constant, and adapter/ibkr/tests/test_wire_versions.py compares
the two. No imports: the adapter loads it on its own.
"""
SOURCE = "marketdata"
CALENDAR = ("market.session.calendar", 1)     # SessionCalendarSchemaVersion
UNIVERSE = ("market.universe.snapshot", 1)    # UniverseSnapshotSchemaVersion
BAR = ("market.bar.completed", 2)             # CompletedBarAdjustedVersion
SESSION_CLOSED = ("market.session.closed", 1)  # SessionClosedSchemaVersion
HISTORY = ("market.close.history", 1)          # CloseHistorySchemaVersion
RETRACTED = ("market.session.retracted", 1)    # SessionRetractedSchemaVersion

# Every (type, schema version) the data job writes.
KINDS = (CALENDAR, UNIVERSE, BAR, SESSION_CLOSED, HISTORY, RETRACTED)

# The inputs the IBKR adapter itself delivers into the stream, from one
# account read per batch (adapter/ibkr/snapshot.py; ADR 0025; the owner's
# decision of 2026-10-18): the engine's account snapshot, the broker snapshot
# (version 1 in a log written before version 2) and each mark. The data job
# never writes them, so they are not in KINDS and the adapter's stream check
# still refuses one in a file.
ACCOUNT_SNAPSHOT = ("account.snapshot", 3)            # AccountSnapshotPositionsVersion
BROKER_SNAPSHOT = ("account.broker.snapshot", 2)      # BrokerSnapshotReadAtVersion
BROKER_SNAPSHOT_V1 = ("account.broker.snapshot", 1)   # BrokerSnapshotSchemaVersion
MARK = ("market.mark.recorded", 2)                    # MarkRecordedEvidenceVersion
# An IRA's adapter (config account_snapshot_version 4, resolve_contracts):
# the account snapshot with its cash, and each mark with its IBKR contract.
ACCOUNT_SNAPSHOT_CASH = ("account.snapshot", 4)       # AccountSnapshotCashVersion
MARK_CONTRACT = ("market.mark.recorded", 3)           # MarkRecordedContractVersion
MARK_UNAVAILABLE = ("market.mark.unavailable", 1)     # MarkUnavailableSchemaVersion
# Fractional capital-path inputs remain delivered history (ADR 0015; ADR 0026 D7-F).
ACCOUNT_SNAPSHOT_FRACTIONAL_CASH = ("account.snapshot", 6)  # AccountSnapshotFractionalCashVersion
# Version 5 records positions in ten-thousandths and states no cash, so it is
# read as history but never written by the adapter or in ADAPTER_KINDS
# (ADR 0015; ADR 0026, D7-F).
ACCOUNT_SNAPSHOT_FRACTIONAL_POSITIONS = ("account.snapshot", 5)  # AccountSnapshotFractionalPositionsVersion
# Version 7 omits settled cash, preserving holdings and total cash (ADR 0015):
# AccountSnapshotFractionalUnavailableSettledCashVersion.
ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH = ("account.snapshot", 7)
BROKER_SNAPSHOT_FRACTIONAL = ("account.broker.snapshot", 3)  # BrokerSnapshotFractionalVersion
ADAPTER_KINDS = (ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT, BROKER_SNAPSHOT_V1, MARK, ACCOUNT_SNAPSHOT_CASH, MARK_CONTRACT,
                 MARK_UNAVAILABLE, ACCOUNT_SNAPSHOT_FRACTIONAL_CASH, BROKER_SNAPSHOT_FRACTIONAL,
                 ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH)
# A mark with no broker last price, which the adapter never delivers.
MARK_V1 = ("market.mark.recorded", 1)                 # MarkRecordedSchemaVersion

# Position-bearing snapshots used for holdings coverage: Boost v3, IRA cash
# v4, fractional IRA cash v6, and v7, the fractional IRA snapshot that states
# no settled cash (ADR 0026, D7-F; ADR 0015). The reader collects instrument
# names only; unknown versions still fail closed.
POSITIONS_SNAPSHOTS = (ACCOUNT_SNAPSHOT, ACCOUNT_SNAPSHOT_CASH, ACCOUNT_SNAPSHOT_FRACTIONAL_CASH,
                       ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH)
# Target-weight fills add their instrument to holdings coverage; v4 belongs
# to the Turtle reducer (ADR 0026, D7-F; ADR 0015).
TARGET_WEIGHT_FILL = ("execution.fill", 5)             # FillTargetWeightVersion
TARGET_WEIGHT_FILL_FRACTIONAL = ("execution.fill", 6)  # FillTargetWeightFractionalVersion
# The owner's Run approval: versions 1 and 2 state no starting book, 3 to 8
# may (OperatorRunApprovedSchemaVersion; a later version is refused until
# this table names it).
RUN_APPROVED_VERSIONS = (1, 2, 3, 4, 5, 6, 7, 8)
RUN_APPROVED_BOOK_FROM = 3

# The adapter's other records. An order report, a retirement and a
# reconciliation have one version in whole shares and one, _FRACTIONAL, in
# D7-F's fixed-point units (ADR 0015; ADR 0026, D7-F). None is in KINDS or
# ADAPTER_KINDS, so none counts as delivered history (DELIVERED_KINDS, below).
ORDER_LIFECYCLE_LIMIT = ("execution.order.lifecycle", 2)       # OrderLifecycleLimitVersion
ORDER_LIFECYCLE_FRACTIONAL = ("execution.order.lifecycle", 4)  # OrderLifecycleFractionalVersion
# A dry-run engine's own report on an order it never sent: a decision, never
# an input (ADR 0026 point 3, "Mode").
ORDER_LIFECYCLE_SYNTHETIC = ("execution.order.lifecycle", 3)             # OrderLifecycleSyntheticVersion
ORDER_LIFECYCLE_FRACTIONAL_SYNTHETIC = ("execution.order.lifecycle", 5)  # OrderLifecycleFractionalSyntheticVersion
# The lifecycle statuses that end an order (ADR 0022).
LIFECYCLE_TERMINAL = ("canceled", "invalid")
# Every version the adapter has ever written for each of IBKR's reports, by
# quantity scale (0: whole shares; 10000: D7-F), oldest first, the current
# one last. An earlier run's log holds the version of the build that wrote
# it and is read back for as long as the chain reaches it (ADR 0027), so a
# version change appends here and never removes or replaces: without the old
# version, no run after that log can start. Version 4 of a fill and version
# 1 of a lifecycle report were the retired Turtle path's, and a synthetic
# report is the engine's own decision, so none is here.
VENUE_REPORT_VERSIONS = {
    "execution.fill": {0: (5,), 10000: (6,)},
    "execution.order.lifecycle": {0: (2,), 10000: (4,)},
}
# Every fill version the data job reads for a run's holdings.
TARGET_WEIGHT_FILLS = tuple(("execution.fill", version) for versions in VENUE_REPORT_VERSIONS["execution.fill"].values()
                            for version in versions)
ORDER_RETIRED = ("execution.order.retired", 1)             # OrderRetiredSchemaVersion
ORDER_RETIRED_FRACTIONAL = ("execution.order.retired", 2)  # OrderRetiredFractionalVersion
RECONCILIATION = ("account.reconciliation", 1)             # ReconciliationSchemaVersion
RECONCILIATION_FRACTIONAL = ("account.reconciliation", 2)  # ReconciliationFractionalVersion
MARGIN_READING = ("account.margin.reading", 1)             # MarginReadingSchemaVersion
# The Flex reader's ledger records (ADR 0019).
CASH_MOVEMENT_TRANSFER = ("account.cash-movement", 2)      # CashMovementTransferVersion
COST = ("account.cost", 1)                                 # CostSchemaVersion
# The engine's decision that it refused the venue report in its own group
# (docs/manual/engine.md, "A venue report the engine refuses").
INPUT_REFUSED = ("strategy.input.refused", 1)              # InputRefusedSchemaVersion
# The same record saying the engine counted the report and then failed
# (docs/manual/engine.md, "A report counted before the engine failed").
INPUT_PROCESSING_FAILED = ("strategy.input.refused", 2)    # InputProcessingFailedVersion

# The extra full snapshot and its reconciliation reserve these ID endings
# in every stream file (docs/manual/market-data.md, "A file the adapter would refuse").
URGENT_SNAPSHOT_SUFFIX = ":urgent-snapshot"
URGENT_SNAPSHOT_ID_SUFFIXES = (URGENT_SNAPSHOT_SUFFIX, URGENT_SNAPSHOT_SUFFIX + ":" + RECONCILIATION[0])

# Every input a run's stream delivers: the data job's KINDS plus the adapter's
# own. A log holding any of these holds copied history, which a fresh run's
# log cannot (ADR 0027); both readers of the log (the adapter's and the data
# job's) count this one table, so they cannot diverge. Operator, approval,
# configuration and reconciliation inputs are not in it.
DELIVERED_KINDS = KINDS + ADAPTER_KINDS

# Recorded reference input, not an engine event (docs/manual/market-data.md).
FX = "fx-ecb"
