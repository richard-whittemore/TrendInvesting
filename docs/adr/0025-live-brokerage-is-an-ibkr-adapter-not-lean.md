# ADR 0025: Live brokerage goes through our own IBKR adapter, not LEAN

- Status: Accepted (2026-10-15, by the owner)
- Date: 2026-10-14

## Context

`docs/architecture.md` and AGENTS.md give LEAN market data and brokerage,
with a thin Python adapter joining it to the Go application. That was
written for backtests and assumed LEAN could also trade live.

It cannot, at this project's cost limit:
- LEAN's Interactive Brokers connector (`Lean.Brokerages.InteractiveBrokers`,
  Apache-2.0) calls `ValidateSubscription()`, which checks for a paid
  QuantConnect licence, and shuts down without one, even on our own server.
- QuantConnect live trading costs about $1,100 a year or more (Researcher
  plan plus a live node). On-premises live trading needs the Institution
  plan. Both are large against the strategies' edge at the owner's account
  sizes (`docs/live-trading/plan.md`, section 8).

The owner chose (decision D4, 2026-10-14) to keep decisions in the Go
application and replace LEAN for live trading only.

## Decision

1. **Live market data, orders, fills, positions and cash go through a new
   Python broker adapter** that talks to IB Gateway over IBKR's TWS API.
   It contains no strategy logic. It turns IBKR events into envelopes and
   decision envelopes into IBKR orders.
2. **The adapter speaks the existing transport**: a Unix-domain socket
   with newline-delimited JSON, one exchange at a time, and the same
   `internal/event.Envelope` (ADR 0014, ADR 0015). Strategy, risk and
   journal code do not depend on which adapter is connected; only the
   engine's identity check (point 3), still to be built, will look at it.
3. **LEAN stays for backtests** and research. The LEAN adapter is
   unchanged.
   - **Only one adapter can drive a live engine.** This is new work for
     the live engine, not something the engine does today: at present
     `cmd/engine` accepts any envelope with a non-empty source. A live engine's
     configuration names its adapter (`ibkr`), and that name is part of the
     configuration hash (ADR 0016). The adapter states its name in its first
     envelope; the live engine will refuse any other, and a second
     connection while one is open, with tests before the adapter is used. LEAN is not installed on the live server, and the
     live socket path is not one the LEAN container mounts.
4. **The client library is IBKR's own TWS API Python client (`ibapi`)**,
   pinned to one released version and its published checksum, vendored
   from IBKR's distribution because the PyPI package lags it. It has no
   runtime dependencies of its own.
   - Considered: `ib_async` (the maintained successor of `ib_insync`). It
     is easier to use, but adds third-party code and transitive
     dependencies between our orders and the broker. The dependency policy
     prefers the smaller surface for code that moves money.
5. **The broker is authoritative for what happened** (architecture.md:
   Go never assumes an intended order filled). The adapter reports:
   - every order acknowledgement, rejection, cancellation and fill
     (ADR 0022);
   - on every start and reconnect, before any order is accepted, the
     account's open orders, the session's executions, positions and cash.
     Differences are classified as ADR 0019 (as amended) sets out: an
     unexplained difference the evidence bounds puts the account in
     **Degraded** (no new risk; risk-reducing orders continue), and only
     unverifiable evidence or an unbounded difference puts it in
     **Halted**. What counts as risk-reducing for a target-weight strategy
     is defined in that strategy's own ADR.
   - **How far back the executions reach.** Through IB Gateway, the TWS
     API's `reqExecutions` returns only executions since midnight, and
     Gateway cannot extend that (IBKR's TWS API documentation, "Executions
     and Commissions"). So:
     - if the journal's last reconciled state is from the same day, the
       session's executions are complete evidence;
     - if it is older (an outage across midnight), the missing executions
       come from IBKR's Flex Web Service trade-confirmation report, a
       durable record of the account's activity, before the account may
       leave Halted. Until that report covers the gap, the evidence is
       `unverifiable` and the account is Halted;
     - the scheduled nightly Gateway restart is set after the day's
       reconciliation and outside trading hours, so a normal restart never
       crosses an open order.
   - The coverage is tested against the pinned `ibapi` and Gateway
     versions in the paper account, and a version change repeats that
     test.
6. **IB Gateway runs headless under IBC** on the Lightsail server, with a
   nightly restart and a weekly second-factor approval on the owner's
   phone. Credentials live only in IBC's configuration on that server.
   They are never in this repository, the journal or the logs.

## Consequences

- AGENTS.md's summary line and `docs/architecture.md`'s boundary diagram
  are amended, now that this ADR is accepted, to read "LEAN owns market data
  for backtests; the IBKR adapter owns live market data and brokerage."
  architecture.md's list of deferred decisions also drops brokerage. Those
  are the only changes to either file this ADR makes.
- The new adapter gets its own test suite in `make check` beside
  `make adapter-test`:
  - unit tests against recorded TWS API callbacks;
  - an end-to-end test against `cmd/engine` like the LEAN adapter's;
  - a paper-account test that is run by hand, not in CI, because it needs
    IBKR's servers.
- Live strategies (momentum, Boost, the bond glide path) are new
  target-weight modules beside the Turtle reducer, not changes to it
  (AGENTS.md rule 4). They need their own ADR before code: the
  target-weight decision contract and its risk limits.
- The adapter is a new place a defect can lose money. Its own limits
  (maximum orders per run, a price band per order, no order without a
  journalled decision) are checked again in Go, so neither side alone can
  send a bad order.
- If QuantConnect's licensing or prices change, this decision can be
  revisited; nothing in the Go application depends on which adapter runs.

## Amendment (2026-10-16): `ibapi` is fetched and verified, not vendored

Point 4 said `ibapi` is "vendored from IBKR's distribution". That is
withdrawn. This repository is public, and IBKR's TWS API is distributed under
IBKR's own licence terms, which may not allow publishing its source here.

*Owner decision 2026-10-16 (#327, option b):*

- **What will be committed (not yet implemented):** one pinned `ibapi` version
  and the SHA-256 of IBKR's distribution archive for it. No IBKR source is
  committed.
- **How it will be installed (not yet implemented):** a fetch-and-verify step
  downloads IBKR's archive and refuses to install it unless its SHA-256 equals the committed one. It
  runs on the live server and on the paper-test machine only.
- **CI** keeps running against the fake TWS client
  (`adapter/ibkr/tests/fake_tws.py`), so it needs no `ibapi`.
- **Unchanged:** the pin to a single released version, IBKR's own client
  rather than PyPI's lagging package or `ib_async`, and repeating the
  paper-account coverage test on a version change.
- **The version, checksum and installation step are not chosen or added
  here.** They are set, from IBKR's official download page, in #327's next PR;
  until then neither `deploy/versions.env` nor `deploy/provision.sh` carries
  `ibapi`.

## Amendment (2026-10-18): the `ibapi` pin

The version and checksum the amendment of 2026-10-16 left open are set in
`deploy/versions.env` (`TWSAPI_VERSION`, `TWSAPI_URL`, `TWSAPI_SHA256`):

- **Version:** IBKR's TWS API 10.51.01, its "Latest" Linux build. IBKR's
  download page says only the Latest Mac/Linux build includes the Python
  API; "Stable" (10.50.02) has Java and C++ only. So the pin is Latest, as
  the one released build that carries `ibapi`.
- **Checksum:** IBKR publishes none. The SHA-256 is of the installer as
  downloaded on 2026-10-18, as for the Gateway installer. IBKR's link is a
  moving one, so when IBKR replaces the file provisioning stops, which is
  intended (point 5: a version change repeats the paper-account test).
- **Fetch and verify:** `deploy/provision.sh twsapi`, a step of its own that
  `all` does not run, downloads the installer and refuses it unless its
  SHA-256 matches; kept apart so that IBKR moving its "latest" link never
  blocks provisioning the Gateway. Installing `ibapi` from it into
  the adapter's environment is written with, and first run by, the
  paper-account test, since that is the first use of the real client.
  CI still runs against the fake.
- The Gateway is pinned at 10.50.1f (stable) and the API at 10.51.01: the API
  client negotiates the server version on connect, and the paper-account
  test confirms the pair works before any account sends.

## Amendment (2026-10-18, owner decision): the adapter's stamping duty after the close

To point 5. The owner decided on 2026-10-18 that the adapter's one account
reading after a session's close is the account as of that close when all of
ADR 0019's conditions (amended 2026-10-18) hold:

- it is taken after the close and before the next open, on the close's own
  New York date (`reqExecutions` reaches back only to midnight, so only then
  does IBKR's list cover everything since the close);
- no order is working or pending at IBKR for the account, from any client,
  in either account read or the last open-order list, and no execution is in
  the account at or since the close, both read from IBKR's own lists as the
  reconciliation at a start reads them;
- every holding has an official close in the batch, so the account is valued
  at the close, and IBKR's own net liquidation at the read is positive;
- the holdings are the previous close's book adjusted by the journalled fills
  since, share for share, and the total cash that book's adjusted by those
  fills within 1% of the net liquidation at the close. The previous close's
  book is the latest account snapshot of the run or of the runs its Run
  approvals chain back to, or the latest starting book an approval states
  (an account's first run's included; ADR 0027, amended 2026-10-18), so a
  fresh run's first delivery is compared too;
- the engine holds no snapshot already stamped at or after that close.

The adapter's duty is to check those conditions at every delivery and stamp
accordingly: from the one reading it sends the engine's `account.snapshot`
and the `account.broker.snapshot` stamped as of the close, the broker
snapshot carrying the true read time, IBKR's own net liquidation, the day's
cash drift and the unexplained cash beside it, and the
`market.mark.recorded` for each instrument the session delivers a bar for,
from the delivered bar's official close, with IBKR's last price beside it.
Nothing is sized from IBKR's price, so no decision needs IBKR market-data
permissions, but the price band compares a checked order's reference price
with it when IBKR gives one (ADR 0026, point 3, amended 2026-10-18). When a
condition fails it stamps the true read time and states why, so the engine
withholds (ADR 0019, amended 2026-10-18).

With an account snapshot now produced, the adapter also sends the
reconciliation record this point calls for, in this flow:

- every delivery carries a reconciliation from its own reading. Once the
  engine holds a book it goes ahead of the delivery's snapshots, so the
  engine classifies the reading against that book before the new snapshot
  replaces it. In a run's first delivery, before which the engine holds no
  book, it goes behind them when the reading was found to be the previous
  close's book; when it was not (or there was none to compare with) it
  goes alone, the snapshots withheld, and the engine classifies it
  unverifiable and halts;
- after every start and reconnect, once the engine holds a book, a
  reconciliation is read afresh once every execution IBKR replayed has its
  commission and its fill is recorded, and sent before any stream input; a
  read whose positions or cash IBKR does not give is tried at most three
  times in a row, then the adapter stops for a person.

A difference is classified as ADR 0019 sets out.

## Amendment (2026-10-27, owner decision, "Flex"): the morning reading's executions proof

To point 5 and to the amendment of 2026-10-18. With Massive's free plan a
session's file arrives the next morning, so the adapter's reading after the
close is taken on a later New York date than the close, where
`reqExecutions` no longer reaches back to the close. Such a reading stands
for the close when, besides ADR 0019's other conditions, it is before the
next open, IBKR's Flex Web Service **Trade Confirmation** report (the
durable record this point already names for an outage across midnight),
read by the Flex reader that morning, lists every execution from the close
up to the midnight `reqExecutions` starts at and none after the close, and
no fill is journalled after the close. The rules, IBKR's documentation they
rest on, and why an Activity statement cannot serve are in ADR 0019's
amendment of 2026-10-27.

## Amendment (2026-10-29, the implementer's reading, put to the owner): an IRA's account snapshot, marks and contracts

To point 5 and the amendment of 2026-10-18, for the IRAs' momentum engines
(ADR 0026, points 2 and 3). Boost's adapter is unchanged.

- **One adapter per account, one template.** Each IRA's adapter is an
  instance of `ti-adapter@<instance>.service` with its own client ID (12 for
  the Traditional IRA), configuration, account file, socket, streams and
  Flex ledger; Boost keeps `ti-adapter-boost.service`, which the template
  refuses to duplicate.
- **The account snapshot it sends is version 4** (`account_snapshot_version`
  4): version 3's positions and net liquidation with IBKR's `SettledCash` and
  `TotalCashValue` from the same account-updates download, both or no
  snapshot at all, with version 3's fail-closed rules.
- **A mark for every name the engine can decide.** On a decision session the
  compact stream carries the ranked members' close histories and no bar for a
  stock newly picked, so the adapter marks each ranked member at its
  universe row's close in that session (the price the engine values it at),
  as well as each instrument with a bar.
- **Each such mark states its IBKR contract** (`market.mark.recorded`
  version 3), resolved by name with IBKR's contract details as a US-dollar
  stock on SMART: exactly one answer, that name's own, agreeing with
  `con_ids` where `con_ids` names it. A class share is asked in IBKR's
  spelling (the data job's dot as a space, `BRK.B` as `BRK B`) and taken
  only from an answer IBKR spells so, symbol and local symbol: a fixed
  spelling, checked, never a guess. An answer not finished within the
  request time is asked once more, after the rest; IBKR's refusal (200) is
  final. Every bulk request (contract lookups, market-data snapshots and
  their cancels) shares one pacer under IBKR's 50 messages a second. A
  name that does not resolve gets no mark, with a warning naming IBKR's
  reason, so the engine refuses any order
  for it (`missing-mark`) and never sizes it on a guessed contract. IBKR's
  last price beside the mark is the price band's comparison, as for Boost.
- **Not decided here:** sending an IRA order (paper) will need the sender to
  name the contract the journal records for the pick; today it names one
  only from `con_ids`, and no IRA order is sent before the paper gate
  (AGENTS.md rule 5).


## Amendment 2026-10-31: Scheduled interruptions and bounded shutdown

The owner's scheduled-interruption policy is operational patience, not a
strategy rule. Read the owner-edited schedule before connecting, reject
ambiguous configuration (including duplicate JSON keys), and journal the
file and windows loaded, or explicitly say the file is missing and no
windows apply. Missing files and empty windows preserve the outside-window
restore timeout.

The shipped schedule is daily **23:40–01:00 America/New_York**, plus
Saturday **00:00–24:00** and Sunday **00:00–14:00** in the same zone.
The weekend windows merge through Sunday 14:00. On Saturday 2026-10-31 the
paper system was unavailable from 15:11 ET; when it returns on a weekend is
not yet established, so the weekend default is provisional, to be revised
from the times this server records, and the owner edits the file when
IBKR's pattern becomes clear.
An end of 24:00 means the next midnight; it is never a valid start.

Windows include their start and exclude their end. Merge touching or
overlapping intervals. A repeated local boundary uses the earlier start
and later end; a nonexistent boundary rolls forward across the DST gap.
Callers supply aware UTC instants and receive aware UTC ends. Validate a
weekly gap on every day of the entire startup calendar year, including both
DST transitions; a merged interval longer than eight days is refused at
startup. The runtime finite-end check remains in force.

A first 1100/2110 inside a window fixes the deadline at the later of the
window end and loss time plus restore_timeout (deployed: five minutes).
Repeated losses do not extend it. Pin the same elapsed duration on a
monotonic clock. Capture both wall-clock and monotonic receipt times for
restoration; receipt at or after either deadline expires the session.
A callback received before both deadlines remains timely when processed
later. Without a receipt time, use that clock's current time. A wall-clock
rollback therefore neither extends the wait nor admits a late restoration.
Before checking expiry, drain only the callbacks queued at entry (including
pending callbacks), stopping early if the loss clears. Then re-check expiry
and the outside-window reconnect before consuming newly arriving traffic;
continued arrivals cannot postpone either indefinitely. An actual socket
close reconnects. Restoration
still requires reconciliation, and scheduled expiry closes with exit 3 for
a Gateway restart by the owner. The journal names the deadline's time zone
and the later occurrence of a repeated hour.

nextValidId establishes ownership of the fixed client ID, before reading
the volunteered order list. An adapter close of that accepted session gets
30 seconds of same-ID 326 retries, including a final attempt at the end;
refused attempts never renew the grace. An unaccepted startup has no grace.
The final connection attempt retains its bounded handshake timeout.

SIGTERM interrupts restoration waits, reconnect backoff, connect-opener
waits and reader cleanup within one second. An abandoned opener closes any
late socket, and an unfinished opener or reader blocks session reuse.
Automatic Gateway restart and making the reporter aware of the schedule
remain separate work; its logged-out page can precede scheduled expiry.

## Amendment — 2026-11-01: bounded Gateway healer

The exit-3 Gateway-restart remedy is now carried out by the healer under the
bounds in [the server manual's Gateway healer section](../manual/server.md#the-gateway-is-logged-out).
This supersedes the 2026-10-31 amendment's owner-only restart remedy and its
statement that automatic Gateway restart remains separate work. The healer
restarts once per incident, subject to a two-hour limit, outside IBKR maintenance
windows, the nightly reset hour, and the Sunday cold restart margin. After
confirmed login it starts only its own failed adapter. The owner veto is
`systemctl reset-failed <adapter>`; the same failed invocation must remain
eligible at each re-check. The manual defines the remaining evidence, locking,
and recovery-time bounds.

## Amendment (2026-11-21): Turtle and the LEAN backtest path are retired

Under [ADR 0029](0029-strategies-plug-in-through-one-interface-and-turtle-is-retired-to-history.md), Turtle and the LEAN backtest path are retired to history.
Point 3, "LEAN stays for backtests and research", is moot: the LEAN adapter
leaves the live tree in a later change, and the research that produced
Boost and Momentum ran on QuantConnect Cloud, not on this adapter. The
consequence that places the live strategies "beside the Turtle reducer" now
reads: behind the strategy interface of ADR 0029. The rest stands.

## Amendment (2026-12-14, owner decision): an incomplete start-up or reconnect read waits and retries when no order is due

**Status: accepted by the owner on 2026-12-14; an owner decision.** The owner ratified it as
proposed. A 30-minute alert and a 6-hour stop were considered and not chosen. It is the
counterpart of the same-dated amendment in
[ADR 0019](0019-broker-reconciliation-is-an-input-and-unexplained-differences-halt.md).

To the amendment of 2026-10-18 (the adapter's stamping duty after the close),
whose last bullet reads: "a read whose positions or cash IBKR does not give is
tried at most three times in a row, then the adapter stops for a person."

**Why.** The stop needs a person to restart the adapter, and the restart
window in the server runbook (D15) can cost a whole session: the weekend
outage of 2026-12-12 was such a case. The original concern was holding the
day's stream "in silence" behind a read that does not complete. A page, below,
answers it: the silence is no longer silent.

**The change, for one case only.** When no order is due, a start-up or
reconnect read whose positions or cash IBKR does not give no longer stops the
adapter after three tries. The adapter:

- keeps its link to IBKR and sends nothing while the read is incomplete;
- reads again with a back-off of 1, 5 and 15 minutes, then every 30 minutes;
- pages once through the existing alert path when the read has stayed
  incomplete for 60 minutes, or at once when a delivery is waiting for it,
  and not on every try.

**What does not change.** The fail-closed rules: nothing reaches the engine,
and no market data is sent, before a complete, reconciled read, and an
unavailable balance is not zero (ADR 0019). When an order is due, the adapter
behaves as the 2026-10-18 amendment says: the read is tried at most three
times in a row, then the adapter stops for a person.

**Effect on earlier text.** This supersedes the sentence "a
read whose positions or cash IBKR does not give is tried at most three times
in a row, then the adapter stops for a person" of the 2026-10-18 amendment,
for the case of no order due only. The earlier text is not edited, so the
evidence stays.

**Clarifications (2026-12-14, supervisor, within the ratified policy).** These
explain the ratified text above; they do not change it.

1. **Order due.** "Order due" is at least as broad as condition 1 of the
   2026-10-18 amendment. An order is due when any of these holds: an order
   is working or pending at IBKR for the account, from any client,
   cancel-pending included (PendingSubmit, PreSubmitted and PendingCancel
   count), in the account read or in the last open-order list IBKR returned;
   the adapter sent an order that is not yet acknowledged or terminal; the
   adapter holds a released decision it has not sent; or the engine
   committed an input whose reply the adapter does not hold, since that reply
   may carry a released order. Anything the adapter cannot tell about
   whether any of these four conditions holds counts as an order due,
   including an open-order list not completed, its own sent orders, held
   replies or unsent released decisions unreadable, or not knowing which
   inputs the engine committed. Whenever an order is due under this item,
   the 2026-10-18 rule applies: the read is tried at most three times in a
   row, then the adapter stops for a person. Positions or cash missing from
   the account read do not by themselves make an order due.
2. **A waiting delivery is not an order due.** A delivery (market data or
   inputs waiting for the engine) is not an order, and it already waits for
   a complete, reconciled read under the fail-closed rule, so the adapter
   keeps retrying and pages at once. Only the engine decides whether a
   delivery releases an order, and it sees the delivery only after a
   complete, reconciled read, so the adapter does not guess (from the
   calendar or anything else) whether it would. Instead item 1 is judged
   afresh at every read, from what the adapter then holds and IBKR then
   shows; whenever item 1 holds, the adapter stops for a person after three
   tries. An order the delivery releases after the complete read is sent
   under the ordinary sender rules.
3. **Episode.** An episode starts at the first incomplete start-up or
   reconnect read and ends at a complete, reconciled read. Its start time and
   what it has paged are kept on disk, so they survive reconnects and adapter
   restarts. There are two pages, and neither cancels the other:
   - **The 60-minute page** is sent at most once per episode.
   - **A waiting-delivery page** is sent at once whenever a delivery starts
     waiting behind the read, whether or not the 60-minute page has been
     sent, once for each waiting delivery.
4. **The episode record.** The record on disk follows these rules, each
   failing toward a page:
   - A missing, partly written or unreadable record is treated as a new
     episode that has not paged, starting no later than now, so it pages.
   - The record is written atomically (written whole, then put in place),
     and a page is marked sent only after the alert path has accepted it, so
     a crash between the two sends the page again rather than never.
   - The record is cleared when the read completes and is reconciled, and
     when the adapter stops for a person, so a later start never resumes an
     old episode that has already paged.
   - A wall-clock step back never extends the 60 minutes beyond the
     record's start: the adapter pages when either the wall clock or the
     time it has itself measured since the start says 60 minutes have
     passed.
5. **Restore deadline and healer.** The 2026-10-31 (restore deadline) and
   2026-11-01 (bounded Gateway healer) amendments of this ADR apply unchanged
   during the wait. A connectivity loss (1100/2110) not restored by its
   deadline closes the adapter with exit 3; the healer then restarts the
   Gateway and starts that failed adapter again, under its bounds. The
   restarted adapter resumes the same episode. The healer acts only on a
   failed adapter, so a Gateway that stays connected but never gives
   positions or cash is not restarted automatically; the page is the remedy.
6. Not yet built; until it is installed, the adapter stops after three tries
   as the 2026-10-18 amendment says.

## Status note (2026-12-15): point 3's identity check is built

The decision is unchanged. Points 2 and 3 call the identity check "still to
be built"; it now is (`cmd/engine/adapter_identity.go`):

- **The name.** The adapter states its name as the source of every envelope
  it composes, its first included. In dry-run, paper and live the engine
  checks every envelope and accepts two sources: the adapter the
  configuration names (`ibkr`), and `marketdata`, the data job whose
  envelopes that adapter forwards unchanged.
- **The refusal.** Any other envelope is refused at the boundary, including
  one claiming a source the engine gives its own inputs (`engine`,
  `operator`, `ibkr-flex`). The sender gets the refusal and the run stops
  with an error naming the envelope's source, ID and type. It is not
  recorded in the durable log, as an envelope that fails validation is not:
  the log has no mark for a refused sender, so a reader would take the
  input for one the engine accepted.
- **Recorded inputs are not judged again.** A resume and the shadow replay
  re-decide a log's inputs whatever source they name.
- **A second connection while one is open** is refused by the transport at
  accept time (`MaxConnections` 1, set in `cmd/engine/engine.go` and enforced
  in `transport/server.go`;
  `TestMaxConnectionsRefusesASecondConnectionWhoseCallsDoNotOverlap`).

## Amendment (2026-12-15, owner decision): a reading after the next open can stand for the close

**Status: accepted by the owner on 2026-12-15; not built yet.** Nothing
changes until it is built and installed.

To the amendments of 2026-10-18 and 2026-10-27, where they say the reading
is taken "before the next open". The same-dated amendment of
[ADR 0026](0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md)
decides that, for every account, a reading taken after that open still
stands for the close when all five conditions it lists hold. The rule is
stated there once, and that text governs. It supersedes "before the next
open" here for that case only; the earlier text is not edited.

## Clarification (2026-12-15): an episode also covers a reading after the close, or for a reconciliation owed, that IBKR does not finish

**Status: ratified by the owner on 2026-12-16**, except "How it is built",
which is build detail, and the closing "What changes, and what does not",
which is a summary. To clarification 3
("Episode") of the 2026-12-14 amendment above, which names start-up and
reconnect reads only and does not say whether one that IBKR cuts off counts.
The point "Departure" below also changes one point of two earlier texts, for
a reconciliation owed that is cut off only: the owner-ratified sentence of
the 2026-12-14 amendment that the adapter pages "at once when a delivery is
waiting for it", and the waiting-delivery page of clarification 3. The
owner's ratification covers that change. The earlier text is not edited, so
the evidence stays.

**Why.** When IBKR does not finish the reading taken after the close for the
day's stream, or the link goes during it, the adapter makes the link again,
reconciles it and takes the reading again, with no limit. Every reconcile can
succeed while every such reading is cut off: the session is never delivered
and nobody is told. The reading for the reconciliation owed after a start or
reconnect can be cut off every time in the same way.

**The clarification (the ratified text).**

- An episode also covers a post-close reading that IBKR keeps cutting off,
  with the same 60-minute page.
- A good reconcile does not end such an episode.
- An episode also covers the reading for the reconciliation owed after a
  reconnect that IBKR keeps cutting off, with the same 60-minute page.
- **Departure from the 2026-12-14 amendment and its clarification 3.** The
  amendment, ratified by the owner, pages "at once when a delivery is waiting
  for it", and clarification 3 sends the waiting-delivery page "at once
  whenever a delivery starts waiting behind the read". For a reconciliation
  owed that is cut off, a delivery waiting behind the reading is named, and
  so paged, only from the second cut-off in a row, so one brief cut-off that
  recovers pages nobody at once. For every other incomplete start-up or
  reconnect read both texts stand.
- A cut-off of either reading that cannot be recorded stops the adapter, so
  its exit pages. A wait whose name cannot be recorded does not: the failure
  is logged, and the adapter goes on.
- **Not judged yet: an order due.** The adapter does not judge whether an
  order is due (clarification 1) at either kind of cut-off, and the record's
  empty `order_due` does not say that none is. So it does not stop after
  three tries there: it reads again without limit, and the 60-minute page is
  what tells a person. That stop is separate work.

**How it is built.** This is build detail, not ratified text.

For the reading after the close:

- The episode starts at the first such reading cut off, or goes on with the
  episode already open, in the same record. Only a finished post-close
  reading, or a stop of the adapter for a person, ends it; a good reconcile
  does not, after a restart either.
- An adapter that takes no post-close readings cannot have one finish, so
  there a good reconcile ends any episode, as before, unless a reconciliation
  is still owed (below).
- The episode goes on through a wait in which no reading is taken (the next
  session's closes file, the executions proof, or a commission), since such a
  wait does not show that IBKR answers in full. The record's reason names the
  wait while it lasts. It sends no second page.
- The record of a post-close cut-off names no waiting delivery, though the
  session's batch waits behind the reading. So it pages at 60 minutes, and
  not at once as clarification 3 has it for a delivery waiting behind a
  start-up or reconnect read.
- When a wait's name cannot be recorded, the adapter tries again while the
  wait lasts. A whole record stays with the episode's start and still pages,
  with or without the wait's name.
- While an episode of either kind is open, the clock is judged at every step
  of the adapter, and about every second of a long wait to connect (the
  nightly restart window, a retry), whether or not there is a link or a
  reading. A step back marks the start unknown as soon as the clock is before
  the latest read, or the measured time reaches 60 minutes and the clock does
  not. Only that mark is written: no read is counted and no back-off changes.
  The clock is judged once, at the top of a step, and the step is not
  interrupted for it. So the mark can come later by as long as the rest of
  that step takes, which can hold a whole reconcile, a delivery with its
  readings, and several inputs sent to the engine one after another. At a
  start it can come later by what the start does between two judgings, such
  as the reconcile. There is no fixed limit on that time.
- **Known limit: the page can be late after a clock step back.** While the
  adapter runs, but for the rest of a step or start above, this needs a
  refused write: if the record cannot be written when the mark is needed, the step
  back cannot be marked, and the page may be late by that step until a write
  succeeds. The step is remembered, and time is
  measured, only by the running process. So if the adapter restarts before
  the mark is on disk, because a write was refused or because the step did
  not show yet, the page may be late by that step. In these cases this
  departs from the 2026-12-14 clock rule (clarification 4), under which a
  step back never delays the page. The first follows from the ratified rule
  that a failed write of a wait's name is only logged. Both are kept as a
  known limit, outside the ratified text, and the owner has not been asked
  about them by name.
- A failure to remove the record, of either kind of episode, is logged. It
  never discards a finished reading or a recorded reconciliation, never
  replaces a stop's own reason, and never stops the adapter at a good
  reconcile.
  The same run tries the removal again at each good reconcile (while a
  reconciliation is owed, not then but when it is recorded for the engine)
  and at each post-close reading that finishes. A removal that fails again is
  logged and stops nothing. If an incomplete read of either kind comes first,
  it starts an episode of its own, with its own start, count and page, in
  place of the left-over record.
- **Known limit: a restart can take a finished episode for an open one.** Only
  the running process knows that a left-over record is of an episode that is
  over. The record does not say so, and at a start it looks the same as an
  open episode's. So a restarted adapter never ends it on a guess: that would
  start an open episode's 60 minutes again and delay its page. The
  limit is left when the adapter restarts before a removal has worked or an
  incomplete read has replaced the record: the removal kept failing, or none
  of the later tries above came before the restart. After
  a stop for a person there is no later try in that run. The restarted adapter
  then keeps the record's old start. So if that start has already paged, the
  60-minute page does not come again for any read left incomplete while that
  record is resumed, whether at a start, at a reconnect or after the close.
  How long this lasts depends on the record:
  - One that a post-close reading began, in an adapter that takes such
    readings, stays through a good reconcile and a recorded reconciliation,
    since neither shows that a post-close episode is over. It lasts until the
    first post-close reading that finishes.
  - Any other record that can be read, and every record in an adapter that
    takes no post-close readings, lasts until the restarted adapter's first
    good reconcile, or, while a reconciliation is owed, until that
    reconciliation is recorded for the engine.

  The record is removed when that reading finishes, that reconcile succeeds
  or that reconciliation is recorded, or, if that fails too, tried again as
  above while that run goes on. A stop of the adapter for a person ends either
  kind too; a removal that fails then is not tried again in that run.
  A newly waiting delivery still pages. The owner has not been asked about
  this limit by name.
- In an adapter that takes post-close readings, a record it cannot read is
  kept through a good reconcile, since it may be such an episode's. It stays
  until a post-close reading finishes or an incomplete read replaces it, or
  the adapter stops for a person.

For the reading for the reconciliation owed after a start or reconnect:

- It counts as cut off when IBKR does not finish it or the link goes during
  it, though each reconcile before it succeeds. The episode starts at the
  first such reading cut off, or goes on with the episode already open, in
  the same record. The reading is taken again after the next good reconcile,
  with no back-off.
- The episode ends when that reconciliation is read in full and recorded for
  the engine, or when the adapter stops for a person; an episode that a
  post-close reading began ends only as above.
- No cut-off is counted inside the nightly restart window.
- The 60 minutes run from the first cut-off. Until a second cut-off comes the
  delivery is not named, and the 60-minute page is the one that comes: when
  the link does not come back, say, or the next reading is held while an
  execution awaits its commission, or is discarded because an order report or
  execution arrived during it.
- Only a recorded reconciliation or the episode's end breaks the row. A read
  that left positions or cash unread names its deliveries at once, as before,
  and a cut-off after it keeps naming them.
- After a restart the record decides, failing toward a page: one that shows
  such a cut-off or unread read, or that cannot be read, counts as the first
  in the row.
- **Known limit: the first cut-off after a restart can name the deliveries,
  and page, at once.** In an episode that a post-close reading began, the
  record goes on showing such a cut-off or unread read after the
  reconciliation is recorded; a record that cannot be read counts as
  showing one; and a record of a finished episode that could not be removed
  still shows one, if that episode had one, since a restarted adapter takes it
  for an open episode. In those cases the first cut-off after a restart is taken as
  the second in a row. This departs from the ratified point above, only by
  adding a page. It follows from the ratified rule that a second cut-off in a
  row names the deliveries. It is kept as a known limit, outside the ratified
  text, and the owner has not been asked about it by name.

**What changes, and what does not.** This paragraph is a summary: it is
outside "How it is built", and not ratified text. The clarification adds the
60-minute page for both readings, but for two known limits: the page can be
late after a clock step back, and it may not come again after a restart with
a record that could not be removed. It makes the waiting-delivery page for a
reconciliation owed that is cut off wait for a second cut-off, but for the
known limit on the first cut-off after a restart. All three limits are in
"How it is built", above. It changes no order, sale or reconciliation rule:
nothing reaches the engine from a reading that is not complete, and an
unavailable balance is not zero (ADR 0019).

## Status note (2026-12-16): the three tries are built for a reconciliation owed that is cut off

No decision changes. The clarification of 2026-12-15 says under "Not judged
yet: an order due" that the stop after three tries is separate work for both
kinds of cut-off. For the reading for the reconciliation owed after a start
or reconnect it is now built, as clarification 1 of the 2026-12-14 amendment
says: whether an order is due is judged at each cut-off and written in the
record's `order_due`, and the third such reading in a row with an order due
stops the adapter for a person. With none due, that reading is taken again
without limit and the 60-minute page stands. For the reading after the close
the text still holds: an order due is not judged there.

Build detail: a good reconcile between two such readings does not start the
count again, since the reading owed is still unfinished; a recorded
reconciliation does, as do a reading left incomplete with no order due and a
restart of the adapter (the count is kept in memory only, as for the other
start-up and reconnect reads). So does the adapter's own wait through the
nightly restart window, made when the reconcile's read is left incomplete
there or the reading owed lacks positions or cash for the third time there.
A reading owed that is cut off inside that window is not counted and leaves
the count as it was, as does a link that only drops and comes back there.
A reading left without positions or cash counts with those cut off.

## Note (2026-12-31): a settlement retry adds nothing for a report (design, not built)

No decision changes. Point 5 makes IBKR's reports the record of what
happened, and the adapter seeds each order's latest status from them in the
order they were recorded. `resolve --run-ended` can today write a report's
input on a second `.run-ended` line, and the reader accepts it, so a later
start replays the report's older status after a later one. Three code fixes
each left a gap, so the settlement is designed first, in
`docs/manual/redelivery.md`, "A retry for a report". Its four rules only
add refusals; none allows what is refused today or changes trading, sizing,
money or settings:

1. The settlement names a report's order by its client order ID alone,
   never by IBKR's order number, which fills do not carry. A report with a
   missing or malformed client order ID, or a status report whose
   `order_id` is malformed or whose order number is outside 1 to 2147483647
   (the IDs the adapter sends), is refused.
2. Each queued copy under the waiting input's ID, a settled input's ID or
   a listed entry's ID is compared with the input or listed entry it is a
   copy of, as the drain compares it, before any write; a difference refuses
   with nothing changed.
3. A retry for a report writes no new line; one that would list a new
   entry or set-aside text refuses with nothing changed.
4. A report's input ID is the input of one `.run-ended` line at most. The
   check is in the file's reader, which every start and every relay command
   that reads the file (`resolve --run-ended` and `retire`) runs, so a start stops
   even with no command run.

Deploy order: before each build that adds rule 1's or rule 4's check to the
`.run-ended` reader is installed, the server's `.run-ended` files are read,
read-only, for a repeat and for any report rule 1 refuses; if any holds
either, the install waits for the owner. So if the two rules come in
separate builds, the files are read again before the second. Until rule 4's
check is installed, no start or command reports such a repeat already in a
file, and each start replays it. Whether the files should also be read
earlier than the first such build is an open point, not decided. A retry
refused under rule 3, for example over entries an older build left,
still has no recorded way forward without the owner's decision. (Clarified
2026-12-31: the reading is repeated before each such build, not only the
first.)

On 2026-12-31, before rule 3 ships, [#2499](https://github.com/richard-whittemore/TrendInvesting/issues/2499)
moves the stop for an earlier run's waiting report already settled as a
line's input ahead of any write to settlement evidence or contact with
IBKR and makes `retire` refuse while that report waits, so neither can
add entries before the retry.
