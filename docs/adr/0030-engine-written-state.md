# ADR 0030: The engine records the state it leaves after each input

- Status: Proposed (draft, awaiting supervisor review and owner ratification)
- Date: 2026-12-22
- Relates to: ADR 0015, ADR 0016, ADR 0017, ADR 0018, ADR 0019, ADR 0022, ADR 0025, ADR 0026, ADR 0027, ADR 0029

## In plain English

Suppose IBKR reports a cancellation and then a fill. The engine refused
the cancellation. Is the order still open? Did the fill pay for any buys?
Today several programs answer those questions by trying to do what the
engine did. They can disagree even when they read exactly the same log.

The proposal is for the engine to write its answers beside the decision,
before the adapter can act on it. Keep the reports too. A trade the engine
refused may still have happened at IBKR. If the engine counted a report
and then failed, it has no finished answer to give. Stop for a person.

## Context

ADR 0027 commits an input even when the engine refuses it. A release
proves only that the order could have been sent. A report can name an
order without acknowledging it, and acknowledging an order need not end
it. A repeated execution can be accepted without adding a share.
Even the absence of a decision tells little. A partial fill can change
the book without causing another order.

The writer already knows the answers. For example, in
`internal/targetweight/momentum_run.go`, `momentumRun.applyFill` knows
whether a fill was a redelivery before it credits the sale, and can go
on to plan buys on that very input. In `internal/risklimit/states.go`,
`Gate.Sale` and `Gate.RetireSale` know whether the attempt is spent.
Replaying these rules separately in each reader also risks applying a
new build's rules to an older run.

## Decision

### 1. One more decision in the same group

For Boost and Momentum, propose `strategy.account.state`, payload schema
version 1. It is a `decision` in both the durable log and the end-of-run
journal. Keep `strategy.engine.state` for its existing purpose, recording
the change to Degraded or Halted. Keep all the inputs and decisions
that explain the result.

The first group stays the configuration alone. A crash there is still a
start cut short (`internal/restart/directory.go`, `CutShort`). From the
second input on, require exactly one state decision, last in the group,
except on processing failure (§3). This includes the approval, inputs
that otherwise emit nothing, ordinary refusals, and operator and Flex
inputs applied ahead of an adapter input. Nothing reaching only the
transport boundary gets a group.

Here is the group when the fill of the last sell releases buys.

```text
input     execution.fill
decision  ... the plans and gate decisions, in emission order ...
decision  strategy.account.state   (sell ended, fill counted, buys working)
commit    sequence and record hash of that state decision
```

The composed handler takes the result at the point the books change and
finishes the record after all work for the input. It must get the actual
verdicts from the handler and gate. In particular, a nil error alone
cannot distinguish a new execution from a repeat. The recorder stamps,
validates and chains ordinary decisions as today. It knows no order rule.

Apply ADR 0027 §§2–5 unchanged. One write of the group including its
commit, one fsync, then and only then a reply. No second file or flush.
A failed write or flush ends the log without retry or release. A failure
to construct, stamp, validate or fit the required record must stop the run
and release nothing. Guard against committing a successful-looking prefix
in `internal/journal/recorder.go`, `Recorder.Apply`, which can record the
entries preceding a bad emission. Preserve any failure evidence. A
committed group lacking its required conclusion is always unusable.

Keep the state decision out of the order reply. Filter it in one place
on both first delivery and requested re-delivery (`cmd/engine/decider.go`,
`committedReply`). The committed group remains whole. Asking again with
the same input returns the same reply or refusal without applying it or
writing a second record. Only a released order marked `send` can go
through the adapter's existing checks.

### 2. What version 1 states

The envelope carries the usual source, strategy version, configuration
hash and payload hash. Its ID is `account-state:` followed by the input
sequence in decimal. Use the input's event and recording times and the usual
`replay.Stamp` for sequence, causation and correlation. The payload names
`account_id`, `strategy_id`, `input_id`, `input_type`, `input_sequence` and
`previous_state_id`. The sequence is the actual input sequence in the log.
The previous ID is null only on the first record of this run. Resolve
IDs within their run. References across runs name the approval link and
the earlier group so equal sequences in different logs cannot collide.

The first record states the whole starting position **after** its input.
It identifies the configuration input that opened this run. A first dry
run without an approval says so. A run awaiting a required approval has
no usable starting state. Never carry another account's or strategy's state.

Thereafter write the resulting values for changed entries only. Each
collection below has a required list of replacements keyed as shown. An
empty list changes nothing. A replacement is complete, never an amount
to add or a command to execute. A cleared value is explicit, for example
a null rebalance. Keep ended orders, counted executions and spent tags
addressable to the end of the run. An ordinary bar can therefore cost
one short record however many orders the account has traded.

| Field and key | What the engine states |
| --- | --- |
| `report`, for this input only | Null except for a fill, lifecycle report, retirement or clearance. State applied, repeated or refused, the order IDs affected, the execution ID if known, and the original input for a repeat or the refusal decision for a refusal. State possible venue naming separately, including “all earlier releases” for an unrecognised ID. Preserve the raw input even when its fields cannot be read. |
| `orders`, by client order ID | Release decision and causing input, tag, account, instrument, side, quantity and scale, limit, mode and send flag. State open or ended, the cause, status and time of the end, quantity filled and remaining. Separately state committed or released to the adapter under ADR 0027's re-delivery amendment, first accepted venue acknowledgement and time, venue ID, possible naming, owner clearance, applied retirement and synthetic end, with evidence IDs. |
| `working_sells`, by instrument | What the gate still reserves against the holding, including unknown quantity, the listing or order references and the snapshot used. A clearance need not free shares. A contradictory IBKR listing can outweigh a recorded end (ADR 0026 points 2.5 and 4). |
| `fills`, by account and fill ID | The one counted execution's input ID and sequence, client order ID, instrument, side, raw quantity and scale, price, commission and execution time. Include the booked value and commission in cents. A repeat points to the original and adds no execution. A refusal never removes an earlier counted fill. |
| `standing`, one per account | Accepted approval ID or null, Normal, Degraded or Halted, incident ID or null, scope of instruments, cash components and orders, order-to-instrument assignments and unknown orders. Give the effective kill switch and engagement, margin level and alarm, last broker snapshot used and read time, with the records that set them. |
| `sales`, by tag and instrument | Tag kind and ID (incident, switch engagement or alarm), trigger, attempted flag, attempt number, client order ID if any, retired count, and the plan, withhold, lapse, retirement or approval that set them. Include any sale still waiting for a reading, its alarm time and whether a qualifying reading has followed. |
| `strategy`, one branch only | Boost's latch, watched and undecided orders, rejection count and orders, and buy stop. For Momentum, the rebalance in progress or null, carried or started here, decision ID and time, phase, exact working IDs and any reason the buys will never be planned. Keep the outcome by decision ID when a rebalance ends. |
| `book`, by basis, and `pending_cash`, by reconciliation input ID | The three uses of cash below. State each undecided residual in signed cents, currency, reconciliation ID and original sequence. A later result settling it names that input and explicitly closes it. |

An order starts committed. Record its move to released in the next
input's group under ADR 0027, even if that input is a bar. Neither
status proves that IBKR saw it. A synthetic end never acknowledges it.

The gate states the attempt it actually charged, including a plan
subsequently refused by the gate or a withhold that spends the attempt.
Degraded becoming Halted keeps the incident. A refused retirement frees
nothing. An applied retirement as never sent reserves the old client ID
against reuse. These distinctions come from ADR 0019, amendment of
2026-10-17, readings 2–4, and ADR 0026, amendment of 2026-10-22.

**Cash has three uses.** Record the source ID, sequence, cutoff, currency,
positions in raw units and scale where applicable, and amounts or explicit
unavailability. Preserve the difference between the latest committed
snapshot and the book the gate actually took. A missing pair must remain
visible even if an earlier snapshot had cash. Give the gate's book its
own snapshot ID, null before the gate takes one. An owner's starting
book can support a comparison before the gate has a snapshot.

1. The daily comparison starts at the latest account snapshot and its
   paired reconciliation's total cash, or the owner's starting book at
   approval time. Record both IDs and whether total cash was read.
   The reconciliation may arrive first or last. Update the pair in the
   group that completes it. Until then the new reading's cash is unavailable.
2. Cumulative unexplained cash starts at the latest reconciliation whose
   cash was compared and matched or explained, or the starting book.
   A later settlement refers back to the original reading and cutoff.
   Record any intervening cashless snapshot and distinguish use of the
   daily basis when the chain has no other basis. For both comparisons,
   state “follow approval” with the previous log name and final hash when
   the source lies before this run. Never read another file in the handler.
3. Momentum's buy budget names its own decision, snapshot, configured
   cash rule, available total and settled figures (absent stays absent),
   holdings after sales, proceeds credited, commitments and balance.
   Keep the figures before the first buy of a reply as well as the
   result, so each step in the engine's calculation can be checked
   (ADR 0026 points 2–3). The adapter calculates its own budget (§5,
   reader 12).

For both comparisons take fills committed after the basis and executed
at or after its cutoff and before the new reading, to the second. Keep
application order as well as execution time.

Use the existing exact units and rounding at each step. In particular
`internal/reconcile/reconcile.go`, `OrderFillChanges`, books commission
once per order in execution-second order, then application order within
the second (ADR 0019, 2026-12-02). A late fill can change an earlier
entry's booked cents. Replace each affected entry in this group and keep
its original identity and time. Never edit the older group or use those
cents as the planner's `SaleProceeds`.

### 3. Refusal and processing failure

Only the four report types in §2 get `strategy.input.refused`
(`internal/targetweight/input_refused.go`, `Handler.Apply`, and ADR 0027's
last two notes of 2026-12-17).

- **On a refusal before counting**, keep the version 1 mark and reason.
  Record the resulting state. No execution, end, retirement or clearance
  is credited to the refused report. A refused fill or status can still
  bar retirement as never sent (`Handler.refusedReport` in
  `internal/targetweight/handler.go`). A later true report is judged on
  its merits. No refusal mark is added for any other input. In particular
  a state record beside an approval proves no acceptance by itself.
  Momentum still requires `strategy.run.approval-accepted`.
- **On a failure after counting**, keep the input, any decisions made
  and the version 2 mark with `outcome: processing_failed`, input ID,
  type and reason.
  **Write no state record.** Flush the group, answer with the error, take
  no more input and exit in error. This covers both the counted last
  Momentum sell whose buys cannot be planned and the Boost retirement
  whose verdict count fails. Neither is an ordinary refusal.
- **Every state reader stops at that failure** with “state needs
  investigation”, even if a later record purports to repair it. The
  preceding state is history. Neither a stated book nor clearing an
  incident makes this log usable. The after-close holdings check still
  counts the fill, the daily summary lists it and the sale pages count
  the report as the [engine manual](../manual/engine.md#a-report-counted-before-the-engine-failed)
  requires.
  Never suggest selling those shares again, assume buys went ahead, or
  certify the book from that evidence.

Keep `internal/journal/refusals.go`, `Refusals`, matching marks by input
position. Only `ErrProcessingFailed` establishes a count on a marked
report. A damaged mark or `ErrMoreThanOneMark` leaves the count unknown
and the state unusable.

### 4. Reading, replay and restart

Read committed groups in order from the configuration. Validate the
header, chain, sequences, kinds, envelope and payload hashes, commit and
group boundaries before using a result. For a verified journal, group
by input and its following decisions. Only the log establishes durability
for restart. Keep record kinds through the read, even for callers that
today pass only envelopes.

Check the supported strategy and recording version, account, configuration,
input and predecessor links, report and mark agreement, required keys,
units, unique IDs and references to the actual releases and reports.
Reject duplicate keys, foreign or missing references, impossible quantities,
a state filed as an input, a misplaced or duplicate state or mark, and
unknown versions or values. Check the entire history needed before
filtering. Never turn an error into an empty order list, an unspent
attempt, zero cash, a cache hit or a search for an older good state.
Report the log and offending group. Apply only complete replacements.
Checking the evidence remains distinct from deciding the report again.

Use a strict versioned payload in `internal/event` (ADR 0015). A change
of shape or meaning needs another schema version and explicit reader
support. Keep the envelope, log and journal formats and chain formula.
Use fixed field encodings, sorted keys for replacements and sets, recorded
order for ordered facts, finite validated numbers and the rounding
barriers in [the development guide](../development.md). No clock, path,
random ID, map iteration order, or fresh broker read enters the result.

- **Crash.** Keep latest-run selection, abandoned attempts, the clean
  stop refusal, and the one torn, uncommitted tail of ADR 0027. Do not
  trim a committed group. Check the state stream before creating a resume
  log. A torn input can be sent again. Leave the old bytes untouched.
  Under the same build, configuration and start, replay the inputs
  through a fresh handler. `internal/journal/resume.go`, `Resume` and
  `compareGroup`, must reproduce every kind and canonical envelope byte,
  state included. A difference refuses resume. No decision is pushed.
  The reducer starts from the inputs alone.
- **Fresh run.** Keep the owner's approval of the latest log by name and
  final hash, the checks against loosening its state and the existing
  first-run and cut-short rules. Carry only what the approval permits.
  Check subsequent adapter settlements separately against that run's
  release, naming and retirement evidence and releasing input. Apply the
  existing retirement rule to this new evidence once, after the log, and
  carry the proof in the approval. The old log never changes. A build
  change still requires a fresh run.
- **Version transition.** More decisions change bytes, output sequences
  and final hashes. Bump `targetweight.RulesVersion` from the version
  then current for both strategies (ADR 0016). Pin new shadow logs and
  sums alongside the old ones. Specify the first rules version requiring
  state so that losing every record cannot make a run appear to predate
  the change. Compare the new decision in
  `internal/shadow/shadow.go`, `Replay`, under the existing comparison
  rules. Declare the expected additions narrowly for the production
  comparison as [shadow replay](../manual/shadow-replay.md) requires.
  Never waive other differences or rewrite old evidence.

An older log has no such record. Keep historical evidence readable as
such, including Turtle under ADR 0029. Rules before 1.43.0 have no marks
and 1.43.0 cannot distinguish a counted failure from a refusal. Neither
silence nor an old mark supplies the missing state. A migrated reader
asked for state fails closed on any required older link too. The first
upgrade therefore needs an agreed transition before installation (§7).
Old readers may skip an unfamiliar decision type. Do not mix them with
the new writer or rely on them for rollback.

### 5. Who reads the state

Each reader below takes the verified history of §4 up to the point it
needs. Share one Go reader of the replacements. A missing record, bad
payload, unknown version, broken link or processing failure has the
consequence given below. No reader falls back to deciding from raw reports.

Give Python the same checked results, for example through a read-only
Go helper. No log records today which engine build wrote it, so the
helper is not pinned to a build. It is pinned to versions instead: the
state record's own schema version (§1), the refusal mark versions, every
other decision payload's version, the schema version of every input
payload the readers decode (fills, account snapshots and run approvals
among them) and the envelope's strategy and recording version that §4
requires checking. The helper names every
version of each it can read, and it refuses any record (or envelope)
carrying a version it does not name. One
helper therefore reads a chain that crosses an upgrade only when it knows
every such version in that chain; otherwise the reader refuses. Whether
the record should also carry the writing build is an open question (§7).
Set a timeout on every call. Return the run identity and last commit read
and check that the result covers the requested input in the right log.
On any error, including an unknown record version or a timeout, fail
closed. Raise `ResolveRefused` in Python. Never treat a
failed call as an empty result or proceed with a send or acknowledgement.

#### Restart and approval

1. **Restart.** `internal/restart/endstate.go`, `ReadEndState`, takes the
   last applicable kill switch, `pendingCashAtEnd` follows later results
   by input ID and `latestSnapshotMissingCash` pairs the latest snapshot
   with its reconciliation. `saleAttemptAtEnd` follows the inherited
   attempt, plans, withholds, naming, refusals, retirements and external
   settlements. In the same package `latch.go`, `latchAtEnd` and
   `approvalIndex`, find Boost's latch and inherited state. `incident.go`,
   `incidentAtEnd` and `incidentScope.placeFromOrders`, widen the scope and
   place orders. `rebalance.go`, `RebalanceAtEnd` and `rebalanceOfAccount`, run
   `event.OrderReports` over releases, synthetic ends and reports and
   checks clearance of a carried rebalance.

   Read those values from the final state. Keep the approval provenance
   checks, including a sole correctly placed Boost approval and Momentum's
   acceptance decision. Use the same result in `ProposeApproval`,
   `CheckApprovedLatch`, `CheckIncidentInForce`, `CheckSaleAttempt`,
   `CheckPendingCash` and
   `CheckRebalanceInProgress`. Keep `RetirementVerdict` for new settlements
   (`internal/targetweight/verdicts.go`). Refuse an unreadable state before
   proposing or accepting an approval, even with an owner-supplied book.
   This also covers `cmd/operator/main.go`, `approve`,
   `cmd/engine/approval.go`, `checkApproval` and `stateBefore`, and
   `scripts/ira-month-check/main.go`, `history`. For a crash,
   `cmd/engine/durable.go`, `checkResumable` and `resumeRefusal`, keep
   the refusal checks and add §4 before `resumeRun`.

2. **Warnings before approval.** `cmd/operator/refused_reports.go`,
   `writeRefusedSaleReports`, `unmatchedReports` and `readLateStatus`,
   match unread reports to earlier sales and count fills to tell a
   harmless late status from a possible unbooked sale. Use the order,
   naming and counted quantities **as of the report**, retaining later
   contradictory evidence. Keep the warning and stated-book requirement
   for doubtful reports. With unreadable state, write no approval.

#### Reporter and dashboard

Files in this section are in `internal/report/`.

3. **Order notices.** `order_lifecycle.go`, `OrderLifecycles`,
   `orderLifecycles`, `acknowledge`, `endSynthetic`, `applyClearance` and
   `retire`, infer delivery from the next input and recheck reports with
   Momentum's `event.OrderReports` and Boost's `risklimit.CheckFill`
   and verdict rules. Read the order and report results in release
   order. Keep the first real acknowledgement, unread-report notices
   and the reporter's own clock
   for overdue orders. `journal_alerts.go`, `journalAlerts`, must still
   refuse the reporter's order list and page on failure. The dashboard
   keeps verified evidence and `ordersUnreadableAlert`, never an all-clear.
4. **Standing at start.** `state_at_start.go`, `StateAtStartAlert` and
   `boostRejections.venue`, `.listed` and `.retire`, rebuild the stop
   between decisions, Boost latch, incident scope, switch, alarm and
   latest pending cash notice.
   Read the final standing, strategy and pending entries. Keep refused
   clearances and the channel's open alerts. On failure page unknown
   standing, preserving known restrictions. Never announce Normal.
5. **Incident and sale pages.** `alerts.go`, `alerts`, `causedStates`
   and `waitingSales`, reconstruct scope, pending decreases and sale
   context. Envelope-only callers also use `boostRejections.readsFill`.
   `sale_alerts.go`, `incidentSale.planned`, `.withheld`, `.retired`,
   `sales.fill` and `sales.lifecycle`, follow the attempt and remaining
   shares, using `restart.SaleRetirements`. Read the standing, tag and
   order at each alert's group. Preserve alert timing and deduplication.
   Warn urgently on uncertainty and withhold any conclusion about shares
   left to sell or an attempt available.
6. **Momentum sell pages.** `incomplete_sell.go`, `readSells` and
   `IncompleteSellAlerts`, and `sell_ended.go`, `SellEndedAlerts` and
   `sellLog.buyPhase`, run separate sell and buy books to find unfilled
   shares, ends, subsequent buys and superseding decisions. Use recorded
   order ends, fills and rebalance outcomes. Keep the special failure
   pages of §3. On doubt say the count is unknown and no buys can be
   assumed. Keep the urgent unreadable-orders page.
7. **Summary and costs.** `summary.go`, `SummarizeWithCosts` and
   `Summary.markRetired`, take state changes, list fill inputs and
   reconstruct record kinds to judge retirements. Read standing and
   applied retirements at the report cutoff. Preserve raw fill listings
   separately from counted executions. `costs.go`, `costsOf`, chooses
   the latest execution revision and matches Flex costs. That remains a
   broker cost comparison. Use the recorded execution identity for the
   engine side and flag unresolved differences. Show unavailable figures
   on failure, never zero costs or a confirmed retirement.
8. **Close readings.** `session_reading.go`, `readingOfSession` and
   `Summary.cashCheckOf`, associate account and broker snapshots with a
   session and display the adapter's drift. `close_reading.go`,
   `closeReadings.observe`, and `snapshot_unreadable.go`,
   `unreadableSnapshots.observe`, infer which reading can end a page.
   Take accepted snapshot IDs and cutoffs from the record. Keep batch
   dating and the adapter's measured drift. If unverifiable, leave the
   check unconfirmed and the warning open.

#### Journal queries

9. **Execution history.** In `internal/journalquery/`,
   `fill_outcome.go`, `recordsRefusals` and `fillOutcomes`, use the rules
   version and paired marks. `decode.go`, `decodeRecords`, labels fills
   and collapses redeliveries for `query.go`, `Fills`. Read the report
   disposition and counted execution reference before any filter.
   Preserve each refused delivery and its reason. Fail the state query
   with the offending file and record before emitting rows.

   `orders.go`, `Orders`, lists events. `query.go`, `Totals`, and
   `positions.go`, `rebuild`, `Positions` and `Reconcile`, use recorded
   executions, including refused reports, through `decodeAggregations`
   and `decode`. Keep that [documented evidence view](../manual/journal-query.md)
   distinct from the engine's count. Any engine figures use only the
   recorded count. Keep scale, conflict, split, snapshot, overlap and
   trailing-fill checks. No partial success or clean reconciliation on
   unreadable state. Keep `processingFailure` fatal.

#### Adapter and data job

Files here are in `adapter/ibkr/` unless stated otherwise.

10. **Close and cash bases.** `book_basis.py`, `previous_close`, `_walk`,
    `_explained_cash` and `_complete`, walk approvals backwards for both
    bases and fills back to release. `_fill_of` reads fill inputs without
    consulting marks. `commission_cents`, `cash_change` and
    `holdings_after` reconstruct their effect. Read §2's bases, counted
    executions and booked cents across verified links. Keep the exact
    fill history needed when an outbox fill changes the rounding.
    Invalidate the old cache. Refuse an unverifiable basis
    (`ResolveRefused`), never substituting a broker balance.

    Boost's version 3 account snapshots state no cash. Without a later
    starting book, the search for the cumulative cash basis goes back
    to the first run's starting book. A migrated reader would fail closed
    at every close because the pre-upgrade logs on that path have no
    state records (§4). Keep today's reader until the transition supplies
    a verified new cash basis for both comparisons (§7, question 2).
11. **After-close comparison.** `loop.py`, `AdapterLoop._since_previous_close`
    and `_transfers`, combine those bases with committed and queued
    executions and the Flex ledger. Use the recorded committed side,
    then include uncommitted evidence once, in the same half-open time
    window. Keep `_journal_fills` checking **all** possible executions
    around the close, refused ones included. Preserve the holdings,
    currency, transfer, cash bound and Flex checks. Unresolved trades
    or unreadable state cannot establish the close or a verified book.
12. **Independent limits.** `limits.py`, `LimitCheck.__call__`,
    `account_from_inputs` and `decision_account`, must keep rebuilding
    the decision snapshot, sell fills, order ends and buy budget from
    journalled inputs through and including the input that released the
    order (ADR 0026 point 3 and the note of 2026-12-12). Count each
    execution once. Independently check the configuration hash, prices,
    age, session, holdings, scale, proceeds, prior buys and limits. Keep
    `released_quantities`, `first_releases` and `_lifecycle_quantities`
    as independent bounds. A refused cancellation leaves the sell open.
    A refused sell fill, a fill after rejection or retirement even if
    refused, or ambiguous evidence still blocks the buys (ADR 0026,
    last note of 2026-12-17). Keep `adapter-limit:sell-fills`.

    The adapter may only compare its own result with the state recorded
    for the releasing input. Compare like quantities, such as the shares
    sold. The adapter's cash ceiling can be higher than the engine's
    budget. Never take a figure for the check from the state record.
    On disagreement or unreadable state, stop for a person before sending.
13. **Report lookup.** `relay.py`, `read_engine_log`, `_mark`,
    `_refusal_reason`, `_records_refusals`, `journalled_reports` and
    `journalled_fills`, attach refusals, separate unmarked and refused
    fill IDs and collect terminal inputs even when refused. A missing
    mark in an older run cannot establish whether a fill counted.
    Give `acknowledge_late_fill`
    the recorded end and disposition. Retain all reported IDs for
    `acknowledge_correction`. Keep `_ends` for a genuinely pending input.
    It cannot override a committed refusal. On failure raise
    `ResolveRefused` and write no acknowledgement.
14. **Which runs to reconcile.** `relay.py`, `run_logs`,
    `_order_ends` and `_open_orders`, accumulate terminal inputs and
    distinct fills across runs against sendable releases. Use recorded
    open orders and subsequent confirmed ends across `run_chain`, keeping
    `PendingInput.settled_orders` as separate evidence. Keep the existing
    session reach. Doubt cannot shorten the walk. Refuse the start if
    a required run cannot be verified.
15. **Never-sent settlement.** `relay.py`, `_settle_ended_run` and
    `_never_sent_evidence`, join releases, reports and retirements to
    handovers, pending replies, refusals and the outbox. Use the recorded
    releasing input, naming and retirement facts. Keep every independent
    veto and proof of non-delivery. On failure settle nothing and leave
    the attempt spent.
16. **Report journal at reconnect.** `loop.py`, `AdapterLoop._journalled`,
    orders reports and refused copies across logs, settlements, pending
    input and outbox. `reports.py`, `OrderReportJournal._seed` and
    `_ended`, rebuild venue status and filled quantity. Seed the committed
    portion from recorded outcomes. Retain report order, venue identity,
    order-number floor, corrections and local undelivered evidence.
    Unreadable state stops startup before sending.
17. **Orders due.** `loop.py`, `AdapterLoop._sent_unaccounted` and
    `_order_due`, compare released quantities with terminal reports,
    fills, handovers and IBKR cumulative executions. Replace only the
    committed order calculation. Keep all independent checks. Unknown
    stays due, never permission to wait as if no order were outstanding.
18. **Extra snapshot.** `urgent_snapshot.py`, `episode` and
    `UrgentSnapshots._look`, infer an urgent sale still waiting from
    alarms, withholds, plans and read times. Read the waiting sale and
    qualifying reading, retaining the adapter's durable claim. If unknown,
    discard stale instructions and take no extra snapshot on their
    authority. `margin_reading.py`, `MarginReadings._held_by_log`, uses
    the last snapshot to predict whether a new reading could spend the
    attempt. Keep `_spends_the_sale` as a prospective check and withhold
    a reading it cannot judge.
19. **Required bars.** `adapter/marketdata/tidata.py`, `_Holdings.keep`
    and `held`, take snapshot or approved holdings plus every instrument
    named by a later fill across the chain. This is a conservative list
    of instruments needing bars. Read the book and counted fills, still
    including every possibly held instrument from the inputs. Refuse the
    job on doubt. A missing record cannot make a bar optional.
20. **Whether the engine holds a book.** `delivery.py`,
    `Deliverer._holds_book`, looks for any committed account snapshot
    in this run to order a batch in `_entries`. `loop.py`,
    `AdapterLoop._reconcile`, makes the same test to decide whether
    reconciliation is due. Keep that test in both places unless the
    record proves the same fact. Even if the gate's book ID is null or
    names an older snapshot, reconcile against the existing book before
    the new snapshot replaces it. Keep `AdapterLoop._last_stamp`'s
    independent time bound over committed snapshots. Refuse delivery or
    reconnect on unreadable state. Never treat doubt as a first reading.

The library function `OpenOrders` in `internal/reconcile/open_orders.go`
uses `expectedOrders` to compare supplied order histories with a broker
observation. No production code calls `OpenOrders`. The gate records
the sells IBKR lists through `Gate.recordBroker` and
`sellLedger.listOpenOrders` in `internal/risklimit/pending.go`. Keep
that independent reading of the broker snapshot.

`adapter/ibkr/flex.py`, `read_chain`, reads the first approval time and
snapshot values, and `probe.py`, `check_engine_log`, checks recorded
inputs and releases. Neither decides whether a fill counted.
`relay.py`, `_released_sessions` and `_order_session`, still date a
release by its triggering input and the earlier release it names.
Keep the independent session check. Refuse a send or resend if its
release history cannot be verified.

### 6. Step 2, in small changes

Each row is one slice, **at most 24 files** including fixtures and
documentation. Numbers refer to §5. Start with the named failing test.
The first slice takes one result all the way from the engine through a
real durable group to restart. Keep it off the installed path until the
whole contract and the upgrade are proved. If the full writer would
exceed the bound, extend that same writer and restart reader one field
family at a time before moving to another reader. Never publish a partial
v1 or make a field optional to land a slice.

| Reader | First red test | What must hold |
| --- | --- | --- |
| 1. Record and restart | `TestRestartReadsTheAttemptInTheCommittedGroup` | An applied retirement frees the attempt once and keeps its number. A refused or torn retirement leaves it spent. |
| 1. Complete restart for orders | `TestRestartReadsTheCarriedRebalanceUntilItsClearance` | Only exact, applied clearance ends the hold. |
| 1. Complete restart for cash | `TestRestartKeepsPendingCashUntilItsOwnResult` | Settling one reading leaves the other pending. |
| 2. Approval warnings | `TestARefusedFillStillRequiresTheOwnersBook` | A late status cannot hide a possible trade. |
| 3. Order notices | `TestOnlyTheRecordedAcknowledgementEndsTheWait` | A refused status and a synthetic end prove no venue acknowledgement. |
| 4. Standing | `TestTheRecordedBuyStopReachesANewChannel` | The second rejection counts before the next decision. |
| 5. Sale pages | `TestSaleAdviceUsesTheAttemptAtTheAlert` | A later retirement cannot change an earlier alert's facts. |
| 6. Sell pages | `TestAFailedLastSellNeverPagesThoseSharesForResale` | Count the sale for the warning and assume no buys. |
| 7. Summary | `TestSummaryUsesTheAppliedRetirementAtTheCutoff` | A refused retirement cannot remove a release. |
| 7. Costs | `TestCostEvidenceSurvivesARefusedFill` | A broker correction stays visible and costs count once. |
| 8. Close comparison | `TestCashCheckUsesTheRecordedSnapshotPair` | No comparison is claimed on a missing pair. |
| 8. Snapshot warnings | `TestARefusedSnapshotCannotClearAnUnreadablePage` | Only a reading the engine used can clear it. |
| 9. Journal query | `TestFillOutcomePrecedesFilteringAndRedelivery` | Keep the refusal and one counted execution. |
| 10. Book basis | `test_late_fill_replaces_booked_cents_across_the_cutoff` | The earlier execution still affects commission rounding. |
| 11. After-close check | `test_an_outbox_copy_moves_the_book_once` | No duplicate shares or commission, no lost execution evidence. |
| 12. Limits | `test_refused_cancel_leaves_sell_open_but_refused_fill_blocks_buys` | Check through the trigger, including its own fill. A redelivered sell fill adds no cash even if the engine credits it twice. |
| 13. Report lookup | `test_refused_end_cannot_authorise_late_fill_acknowledgement` | No acknowledgement on a false end. |
| 14. Log selection | `test_an_unconfirmed_end_keeps_the_earlier_run` | A needed release stays in reach. |
| 15. Settlement | `test_a_named_order_cannot_be_settled_as_never_sent` | A refused report can still veto settlement. |
| 16. Reconnect | `test_seed_counts_the_recorded_execution_once_across_pending_copies` | Keep the venue ID and the counted quantity. |
| 17. Order due | `test_uncertain_recorded_end_still_counts_as_due` | No unchecked wait on an incomplete read. |
| 18. Urgent snapshot | `test_only_a_qualifying_read_answers_the_waiting_sale` | A stale reading cannot discharge the wait. |
| 18. Margin reading | `test_unverified_snapshot_holds_the_margin_reading` | No reading on a guessed basis. |
| 19. Data job | `test_uncertain_fill_never_makes_a_held_bar_optional` | A possible holding keeps its required bar. |
| 20. Batch order | `test_any_committed_account_snapshot_requires_reconciliation_first` | A committed snapshot requires reconciliation first even when the gate's book ID is null or names an older snapshot. |
| 20. Reconnect reconciliation | `test_an_unreadable_book_never_skips_reconciliation` | Never infer a first reading from unreadable state. |

In the first slice also start red on
`TestProcessingFailureCommitsNoStateAndBlocksRestart`. Use both cases
from `internal/targetweight/processing_failed_test.go` and its plain
refusal control. Test flush failure before reply, crash after commit,
re-delivery, a configuration-only start, a clean stop, and divergence
on changing only a state value. Validate payloads with the event marshal
tests. Require byte-identical replay on amd64 and arm64. For every reader
run the same cases with a required record missing, malformed, duplicated,
misplaced, at a future version and beside a processing failure. Include
intact chains so the state checks themselves must fail. Use the engine's
recordings for both languages and the primary evidence for goldens.

## Alternatives rejected

- **Have one reader replay the rules for everybody.** Still asks the
  installed build what an earlier build must have meant.
- **Write only when something changed.** A reader must know the rules
  to distinguish a missing result from no change.
- **Copy every execution after every bar.** Work grows with the entire
  history on each input and eventually one record cannot be read.

## Consequences

The extra decision counts against the existing emission, line and run
bounds. Measure the largest group, log growth, recovery time and memory
on the long Boost run and Momentum warm-up before enabling it. Keep the
8 MiB line limit and the existing ceilings. Stop before send on overflow.

This proposal changes recorded evidence. **No strategy rule changes**
(AGENTS.md rules 3–4, ADR 0026 and ADR 0029). No blending of accounts,
change of sizing, order eligibility or cash policy, relaxation of a
limit, reconciliation, approval, replay or alert check, or permission
to trade live. The broker remains authoritative for what happened
(ADR 0025). The engine is authoritative for what it counted. The adapter
still makes its independent limit check from journalled inputs. The
state record can stop a send on disagreement, never authorise one.

## 7. Open questions for the supervisor and owner

1. **Supervisor and owner.** Ratify the extra decision and the proposed
   stricter failures? ADR 0027's re-delivery amendment says the lifecycle
   needs no new record. Its approval notes describe silent refusals.
   This proposal adds evidence even there and withholds the state from
   replies. It also blocks all Boost approvals after processing failure,
   including cases where today a warning and a stated book suffice.
   Identify and ratify the amendments to ADR 0027 and any change to the
   prescribed sources in ADR 0026 §5 before implementation.
2. **Owner.** How should the first new run prove the old run's closing
   state and any earlier cash or order history it still needs? A starting
   book alone proves no latch, attempt or open order. Boost's cumulative
   cash comparison can reach back to the first run, before state records
   existed. The transition must supply a verified new cash basis for
   both comparisons. Should the owner confirm holdings and cash in a new
   starting book in the first approval after the upgrade? Agree the evidence,
   approval and rollback procedure before switching builds. No automatic
   conversion, rewriting or bypass is proposed.
3. **Supervisor.** Is the cost of a record on every input after
   configuration acceptable? Confirm the size measurements, how Python
   will read the state under §5, the shadow declarations and how to
   prevent an older reader from silently skipping the new decision
   before rollout.
4. **Owner.** Should journal queries offer separate counted totals and
   positions alongside today's recorded reports? Keep the two meanings
   distinct pending that decision. Changing the adapter's independent
   limit check or its sources is outside this proposal (ADR 0026 point 3
   and the note of 2026-12-12).
5. **Supervisor.** Should the state record also name the engine build
   that wrote it, so the Python helper (§5) can be pinned to a build as
   well as to the versions §5 lists? Until it does, the helper refuses
   any record (or envelope) carrying a version it does not name.
