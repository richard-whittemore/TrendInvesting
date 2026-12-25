# Owner's manual

Plain-language chapters for the owner, written for someone who owns the
money but did not write the code. Each says what a piece does, why it
exists, which decisions (ADRs, plan sections) and tests back it, and what
can go wrong and what the program does then. Read them in the order below,
from "what is this program" to "my first paper order".

## What this program is

Two accounts trade on IBKR paper (`docs/live-trading/plan.md`, sections
1 to 3). Boost started on 2026-11-20. Its first paper order filled on
2026-11-24. The Traditional IRA started on 2026-11-30 after its own paper
gate, with its own adapter (`ti-adapter@trad-ira`). Its first month-end
rebalance filled on 2026-12-01. Nothing is sent to a real account.

| Account | Rule | Chapter |
| --- | --- | --- |
| Joint taxable account, on margin | **Boost** targets 98% in SPY. After a sharp drop in an uptrend, it raises the target to 147% until SPY closes strictly above its 5-day average | [boost](boost.md) |
| Traditional IRA (the Roth IRA is on hold, owner decision of 2026-11-03) | **Momentum** ranks qualifying US stocks each month by their adjusted return from 252 sessions ago to 21 sessions ago. It picks up to 25, highest return first, with at most three per labelled sector. The bond sleeve grows with your age | [momentum](momentum.md), [glide path](glide-path.md) |

Both accounts run on one Lightsail [server](server.md). Each has its own
IB Gateway, a daily data job that fetches prices from Massive and an
**engine** that makes every decision and writes it down before anything
is sent. A separate **adapter** carries the engine's orders
to IBKR and IBKR's answers back. A **reporter** and a **dashboard** tell
you what happened. Nothing trades with real money until the limited-live
gate (plan section 9, Phase 5).

## Built today and not built yet

This is the one list for the whole program. Other chapters link here
rather than keep their own. It covers `main` as of 2026-12-24. The table
notes separately what is installed on the server.

| Piece | Built today | Not built yet |
| --- | --- | --- |
| Boost rule and its order | Yes; parity passed on every session compared | — |
| Momentum rule, order planner, glide path | A [broker listing](momentum.md#ibkr-lists-an-order-and-its-retirement) with a `tw-` ID this run never released stops Momentum from 1.48.0, once installed. Only D7-F is accepted at start. D7-L is retired and kept for replay. Parity passed for the rule, the glide path, the minimum lot (D7-L), the IRA buy delay and buy scaling without a cash buffer, on the rules as they stood on 2026-10-19 (`docs/research/parity-2026-10.md`, "Remaining scope: result" and "Comparison, round-4 tool"). The Traditional IRA trades D7-F at a one-share increment with a 1% cash buffer, so D7-L's pass does not cover what it runs. D7-F at increment 1: its own tests (ADR 0026, "Amendment (2026-10-18, owner decision): the remaining parity scope"). The 1% buffer and the per-order slack: own tests, no parity PASS since the buffer (parity.md reads ADR 0026 point 2's rerun as covering buffered buy scaling) | The parity rerun of buffered buy scaling, which [parity](parity.md) reads ADR 0026 point 2 as asking for, is planned (issue #892): its template, comparator and owner's runbook ([parity-892-runbook](../research/parity-892-runbook.md)) are built, its runs not yet made; the IRA has traded on paper since 2026-11-30 without it, and until it passes the path is not described as parity-checked; if it fails, what that means for the running IRA is the owner's decision |
| Risk gate: hard limits, Normal, Degraded, Halted, kill switch, sale back to 98%, margin alarm | Yes, and the adapter's second check of order size, price band, orders per decision, exposure and IRA cash before calling IBKR ([momentum](momentum.md), "The hard limits in plain words"). When an urgent margin reading finds the last full snapshot too old to size the sale, the adapter takes one extra full snapshot at once ([IBKR adapter](ibkr-adapter.md#the-extra-full-snapshot-for-an-urgent-sale)); its adapter part is on the server since 2026-12-16, and it waits for the next engine, on rules 1.40.0 or later, to be installed there. `parity limits` puts the backtest's IRA orders through the same gate under a given configuration, by hand ([parity](parity.md), "The hard limits against the backtest's orders") | An automatic Degraded state for an adapter refusal (it stops and pages instead); a page when margin readings stop during the day; a pass of every backtested order (ADR 0026 point 7, item 4): the check cannot judge the kept IRA runs, planned in whole shares, under `trad-ira.config`'s D7-F sizing until the D7-F runs (issue #892) exist, nor Boost, whose kept export records no net liquidation (the template now does; its run and the Boost evaluation are not made). The check cannot test the price band |
| [Adapter check before sending](momentum.md#the-hard-limits-in-plain-words) | The adapter mirrors the engine's check | Independent hard limits, decided in the ADR 0026 amendment of 2026-12-24. The record of each send verdict is written and tested (`adapter/ibkr/verdict_record.py`, [IBKR adapter](ibkr-adapter.md#the-send-verdict-record)), but nothing calls it yet |
| Durable log, crash resume, approved fresh run | Yes. Both `operator approve -log` and the engine's `-approval` check refuse [a previous log that belongs to another account or whose identity is unclear](restart.md#a-previous-run-of-another-account) once installed; refusing one whose opening configuration does not verify against its configuration hash is built and not yet installed. From rules 1.46.0, a refused broker snapshot or reconciliation stops the engine. Both the engine and the adapter refuse to start on that log or one with a refusal mark they cannot fully validate. [Stop for a person](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation): keep both stopped and the log and the adapter's pending input unchanged; there is no built route on from that log yet. A clean stop marks its log, and a marked log is refused for resuming ([restart](restart.md), "What the engine cannot tell"); on the server once this engine is installed. Built and not yet installed: `operator approve` refuses a log whose open-order listing, after the incident's sale or an order named in its `-never-sent` file was released, could list it without identifying it; the engine's approval check repeats this for the incident's sale and the settlements the approval carries ([restart](restart.md#a-listing-that-could-name-the-sale)). Merged, and waiting for the operator to be installed on the server: `operator approve -log` writes no approval, for Boost or an IRA, with or without a stated book, from a log holding a refused broker snapshot or reconciliation, the engine's record that it counted one and then failed, or any refusal mark it cannot fully validate against its own group, by the engine's own rule ([operator](operator.md), the `no approval is written from <log>` rows) | A recovery route after a refused broker snapshot or reconciliation (a fresh-run approval or any other way on from that log) |
| The engine's record of a venue report it refused | Yes, for both strategies, read by `operator approve`, the fresh run's start check, the reporter, the dashboard, the adapter (at its start, and when it checks the buys a Momentum sale releases) and `acknowledge-late-fill` ([engine](engine.md), "A venue report the engine refuses"). The engine needs a manual install on the server. With any refusal mark, even a damaged one, [`journal-query`](journal-query.md#refused-reports) withholds recorded values, identifiers and reasons from that whole file in every view and error. Record rows give file lines and fixed labels. If a mark cannot be paired, `fills` withholds every fill's details and shows unmarked outcomes as `not recorded` when it can list the file. Combined `totals` are withheld. `totals`, `positions` and `reconcile` exclude refused fills. `reconcile` fails on a selected refused fill even after accepted redelivery. `orders` treats a refused status or retirement as no end, `operator` shows a refused clearance as not cleared, and `refusals` lists refused reports | A journal-query report on a log holding a refused report whose payload cannot be read; the comparison after the close, the daily summary (except for a retirement the engine refused: [alerts and dashboard](alerts-and-dashboard.md), "Reading the figures") and the state page at the reporter's start still count or show a refused report like any other. Three of the adapter's checks don't read the record yet: which earlier runs' logs it still needs, whether an order is still open before planned maintenance, and whether the order named in `acknowledge-late-fill` had ended |
| The engine's checks for repeated top-level field names and for the source, type, configuration hash and full strategy version of each socket request | Yes, in dry-run, paper and live ([engine](engine.md), "What can go wrong"). The new checks take effect on the server after [shadow replay](shadow-replay.md) and manual installation of the engine. | — |
| The engine's check of a key repeated at any depth, a key outside ASCII, or nesting past 9997 levels in a broker snapshot, reconciliation, fill, order status, retirement or clearance | Built (Boost rules 1.50.0, Momentum rules 1.51.0), not yet installed: such an input is refused before it is read, committed with its refusal mark, and the run stops for a person ([engine](engine.md#an-input-that-repeats-a-key); [the stop sentence](restart.md#the-stop-sentence)) | A recovery route on from such a log; a check of an end-of-run journal's preceding inputs at a payload depth of 9998 |
| Shadow replay of a new build before its install | Yes: `ti-engine shadow-replay` re-decides copied logs on the Mac mini; the release step replays the Linux x86_64 program it built against committed synthetic logs, and publishes the result with it, attested: `ti-release --engine` installs an engine only on a PASS, and the release's other programs install either way; a nightly run builds `main` the same way and replays it, and a difference fails that run only. The committed logs are dry runs: Boost's trend, boost, latch and exit, and one Momentum rebalance; no fill, sale, refusal or risk-off month ([shadow replay](shadow-replay.md), "In the release and nightly on main") | Replaying the server's real logs automatically (on the Mac mini, since they name the accounts); copying the logs from the server's backups; committed synthetic logs with fills, sales, refusals and a risk-off month (paper runs) |
| Engine on the server | Boost on IBKR paper trading on the server since 2026-11-20, after a dry run from late October; its first paper order filled 2026-11-24. The Traditional IRA's engine on IBKR paper trading since 2026-11-30, from `trad-ira.config` (the account and your birth month named on the server), after a dry run and its signed drill checklist ([IRA drill checklist](../runbooks/ira-drill-checklist-trad-ira.md)); its first month-end rebalance filled 2026-12-01, in whole shares (ADR 0026: IBKR refuses fractional orders through its API); provisioning supplies dry-run configurations for all three accounts and keeps existing files. Paper trading was rehearsed end to end with the real engine (`deploy/rehearse-paper.sh`). The Roth IRA has a template. Its engine and adapter stay stopped while trading is on hold | Fractional IRA orders (IBKR's API refuses them); the owner's decision on buys from unsettled proceeds in the real IRA, a cash account, before it goes live |
| Daily data job | Boost's stream and timer, and the [Traditional IRA's compact stream](market-data.md#a-job-for-the-iras) (`ti-data@trad-ira`, its timer ten minutes after Boost's, holdings from the engine's log and the Go ranker installed on the server). [One-day recovery of grouped bars](market-data.md#re-fetching-one-grouped-file) is built and awaits a `ti-data` install. Provisioning also enables the Roth data timer. Its job waits for the first run. | The job's line in the daily summary and the dashboard |
| IBKR adapter | Connection, account reads, the main loop, the link to the engine's socket, a start command and unit, the real client, paper sending, re-delivery and the settling commands, and delivering the data job's daily file behind one account reading after the close: the account snapshot and broker snapshot as of the close when nothing is working at IBKR and nothing has executed since (else at the read time, with the reason), and SPY's mark from the official close; for the Traditional IRA its own unit (`ti-adapter@trad-ira`, client ID 12), the account snapshot with settled and total cash, a mark and IBKR contract for every ranked stock, and the same-day probe ([IBKR adapter](ibkr-adapter.md), "The IRAs' adapter"); all against a stand-in gateway built from `ibapi`'s own shapes, rehearsed with the real engine ([paper trading](paper-trading.md), "A paper day"), and checked in `make check` by whole-day scenarios that run the data job, the adapter and the real engine on one clock ([scenario tests](scenario-tests.md)); a start or reconnect read without positions or cash, with no order due, waits and reads again instead of stopping, its episode record paged from by the reporter ([IBKR adapter](ibkr-adapter.md), "A reading of positions or cash that stays incomplete"; on the server since 2026-12-16); each order number saved on disk before its order goes out, so a fresh run never uses an older run's number again ([IBKR adapter](ibkr-adapter.md), "The saved order number"; on the server since 2026-12-16, though the Traditional IRA's file is not written until its next order, so its earlier numbers are not in it yet); every start walks the linked logs' book basis afresh, never from the kept `.basis` file, and stops for a person on a chain, mark, cash or fill fault, including a first snapshot committed while its reconciliation is still queued ([IBKR adapter](ibkr-adapter.md#the-book-basis); built, not yet on the server) | Letting an account reading taken after the next session's open stand for the close, under five conditions (ADR 0026, "Amendment (2026-12-15, owner decision)"): the rule itself is written and tested (`adapter/ibkr/late_reading.py`), but nothing calls it yet, so such a reading still withholds the session |
| Morning reconciliation | The engine's comparison, states and alert; the adapter's read delivered to the engine at a run's first delivery, every start and every reconnect | The checks after fills and before orders, and on a timer; the check of open orders (its comparison is written, but the engine does not run it yet); the joint account's cash on the server (Boost's engine compares it when the adapter sends account snapshot version 4, but the joint account's adapter still sends version 3, which states none: [reconciliation](reconciliation.md), "The joint account's cash"); any command to record a missed event |
| Flex reader of deposits, withdrawals and costs | The reader and its templated unit and timer, one instance per account, writing each new transfer to the account's ledger and each interest, fee and commission adjustment to its costs ledger; the engine's reconciliation counts both; the daily summary and the dashboard read the deposits and withdrawals; reading both accounts' real paper statements on the server (`ti-flex@boost` and `ti-flex@trad-ira`, each timer enabled) ([reconciliation](reconciliation.md), "Deposits and withdrawals, read from IBKR"); one page when a reading fails or is set aside, through the failed unit. [Flex token expiry](reconciliation.md#flex-token-expiry) warnings and the seven-day page are built, pending installation and date entry | A reminder while the reader stays broken, and a page when a reading never ran (its start refused because the secrets are locked); the engine reading the dividends file the reader can write behind its `--dividends` switch (the switch is built, off on the server until that engine is installed; the engine's decoder for the file is built but not connected, so no dividend becomes an engine input yet) |
| Reporter and dashboard | Both programs, installed on the server; the reporter checks every 5 minutes, around the clock, pings the outside heartbeat (Healthchecks, which pages you through Pushover when the pings stop) at the end of every clean firing that finds no trading unit failed (a failure a maintenance window holds excepted), and pages you within a minute when the engine, the adapter or the reporter unit fails, and once when an adapter's start or reconnect read has stayed incomplete for 60 minutes or holds a delivery waiting; on the server since 2026-12-16, though a line that needs a record only a newer engine writes stays empty until that engine is installed: the daily summary's and the dashboard's "Trades skipped" line for a fractional trade, which shows the money it was worth and the recorded increment instead of "0 shares"; the page for an IBKR snapshot whose open orders, net liquidation or Excess Liquidity could not be read, a second check; the daily summary and the dashboard's Orders card saying "retired without being sent", with the reason, for an order never sent; the Traditional IRA's page for a reading after the close that could not stand for the close on a day with no decision ([market data](market-data.md), "When a failed reading pages you"); the urgent "venue report ... not read" page for every fill the Boost engine refuses, whether its order is waiting, acknowledged or retired ([order lifecycle](order-lifecycle.md) says what its first check can page); built and still to be installed on the server: the unit change that switches on the dashboard's card line for an adapter waiting for a complete IBKR reading (the dashboard build is there; `provision.sh services` installs the unit). The reporter update that [masks account numbers and keys containing them on ntfy and Pushover](alerts-and-dashboard.md#account-numbers-on-the-phone) is built but not yet installed on the server, and so is the one that stops asking ntfy or Pushover for the rest of a run once a request to it gets no answer, so a stalled channel costs a run one send timeout and no longer holds back the other's pages ([alerts and dashboard](alerts-and-dashboard.md), "Where alerts go"), and so is the one that keeps an order "released (send requested)" in the daily summary and the dashboard when the log marks its retirement refused, and says "Retirements not read" there, on a day the log records a retirement, when a mark in the log cannot be read ([alerts and dashboard](alerts-and-dashboard.md), "Reading the figures"), and so is the one whose routine "order ... retired" message, for an order a report from IBKR in the log names, says IBKR reported on it and to check IBKR instead of saying no venue received it ([order lifecycle](order-lifecycle.md)), and so is the one whose hand-sale steps keep an incident's sale attempted when the log marks its retirement refused ([states and kill switch](states-and-kill-switch.md), "Selling by hand safely"), and so is the one that never lets a maintenance window hold an engine, adapter or Gateway service failure while a session is near ([alerts and dashboard](alerts-and-dashboard.md), "Maintenance windows"), and so is the one that sends the heartbeat ping only on a fresh, passing clock check read from the host clock record under its lock, and otherwise logs one "heartbeat withheld" line and sends no ping ([alerts and dashboard](alerts-and-dashboard.md), "The clock at the ping") | The owner's Healthchecks check and its Pushover integration (owner steps, [server](server.md)) |
| Operator tool and journal-query | Both programs, installed on the server, and the engine's operator inbox, created by the provisioner and passed by the service file; since 2026-12-16 `journal-query orders` on the server shows a fractional skipped trade's money and increment instead of "0 shares wanted", and lists an order retired without being sent as `retired`; `operator acknowledge` refusing an `-account` that isn't the account its key ends with is built and waits for the first `sudo ti-release --engine` install, which brings the operator with it (a hand-copied engine does not) | — |
| Tagged releases | The eight Go programs built as a tagged GitHub release with checksums and an attestation, tagged automatically (next patch) after a merge that changes a program or `go.mod`/`go.sum`, installed with `sudo ti-release vX.Y.Z` (`--rollback`, `--status`; `--auto-only` leaves the `weekend` class for later, `--confirm` asks a program once more just before the swap (nothing uses it), and `--installed` prints the tag each program is on), the engine and `operator` together, only with `--engine` at an approved fresh run; one list (`ti-release --programs`) names each program and its install class ([server](server.md), "Upgrading the programs"). The release installer and `provision.sh services` share a lock ([deploy order](server.md#installing-a-build)). Installs are by group and by hand; automatic installs will not be built (owner decision, 2026-12-17; "Automatic installs" there). In use on the server since 2026-12-17, when the first release (v0.1.68) was installed without `--engine`; until the first `--engine` install, the engine and `operator` stay on the hand-installed build. `ti-release --status` says what is installed now | The Python adapters and data jobs, which still install with `provision.sh` |
| Server | Provisioning, two Gateways (the joint login's and the IRA's `ti-gateway@trad-ira`), the firewall, pinned downloads; a Gateway takes its IBKR session back and pages once when another login displaces it; a port guard keeps each Gateway on the server's loopback only; built but not yet installed: a watchdog that restarts networking when the primary interface fails, and a page when CPU steal stays high ([server](server.md)) | Backups |
| Mac mini rehearsal container | [Local rehearsal](mac-mini.md) with systemd, four persistent volumes, fixed service IDs and a clock check every 15 minutes. The container runs without privileged mode and masks the Gateway unit. `deploy/mac-mini/up.sh` refuses a Desktop or iCloud checkout and a container it did not make. It installs the arm64 programs you supply in `TI_DIST`. Provisioning creates each engine's operator inbox for the [kill switch](mac-mini.md#the-kill-switch-in-the-container). The TWS API and adapter are separate installs. The [test](mac-mini.md#what-backs-this) checks a throwaway container. Your [local installation](mac-mini.md#the-programs-on-the-mac-mini) is unverified. | Dashboard access from the Mac, the `ti` command and nightly backups |
| Day-trade counter for the joint account | Retired, live and paper (owner decision 2026-12-16; ADR 0026): nothing is built and none is kept by hand, because Boost decides once a day from the close, so its own rule makes no same-day round trips; the Excess Liquidity alarm is the guard. Since 2026-12-10 IBKR applies the intraday margin standards to the live joint account, not the pattern-day-trader rule; an intraday margin call is met within five business days ([margin warning](../runbooks/margin-warning.md), "An intraday margin call") | — |

**Current versions** (each chapter's "since version x" is history; these
are what this build runs):

| What | Version |
| --- | --- |
| Target-weight rules | 1.50.0 for Boost (`RulesVersion`) and 1.51.0 for Momentum (`MomentumRulesVersion`). From Boost 1.50.0 and Momentum 1.51.0 a broker snapshot, reconciliation, fill, order status, retirement or clearance whose payload repeats a key at any depth, states a key outside ASCII, or nests deeper than 9997 levels is refused before it is read and stops the run: [engine](engine.md), "An input that repeats a key". No earlier Boost rules version is listed as recoverable (`BoostRecoverableRules` is empty), so after a Boost rules bump the install hold applies: [restart](restart.md), "The recoverable list". From 1.49.0 an incident's or kill-switch engagement's sale back to 98% is withheld (CONTAINMENT REQUIRED, the one attempt) whenever IBKR lists any sell of the instrument, even one this program released: [the sale back to 98%](states-and-kill-switch.md#the-one-sale-back-to-98). From Momentum 1.48.0 the engine refuses an ambiguous open-order row or a listed `tw-` ID this run never released. From 1.47.0 a momentum order an accepted IRA broker snapshot lists exactly is never retired as never sent, and a snapshot listing an order already retired is refused and stops the run: [momentum](momentum.md#ibkr-lists-an-order-and-its-retirement). Since 1.46.0 a total cash in the reconciliation (`account.reconciliation`), or a net liquidation or excess liquidity in the broker snapshot (`account.broker.snapshot`), that the record leaves out or sends as `null` is unreadable, never zero; a record of either kind that repeats a top-level field, or a broker snapshot that leaves net liquidation out beside IBKR's figure at the read, is refused ([reconciliation](reconciliation.md#what-the-adapter-sends)). Any refusal of either kind is recorded beside the input and [stops the run](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation). Since 1.45.0 a sell IBKR shows as larger or still working after cancellation counts at IBKR's remaining quantity, as explained in [the sale back to 98%](states-and-kill-switch.md#the-one-sale-back-to-98); since 1.44.0 a report the engine counted before it failed is recorded as that, never as refused, and the engine stops: [engine](engine.md), "A report counted before the engine failed"; since 1.43.0 each fill, order status, retirement or clearance the engine refuses is recorded as refused beside the input, with the reason: [engine](engine.md), "A venue report the engine refuses"; since 1.42.0 a fill or status report from IBKR that the engine refuses stops the retirement, as never sent, of the order it names: [engine](engine.md), "A refused report from IBKR, and the order it names" |
| Margin reading (`account.margin.reading`) the adapter sends and Boost's engine reads | 1 |
| IBKR broker snapshot (`account.broker.snapshot`) and mark (`market.mark.recorded`) the adapter writes | 2 (an IRA's marks: 3, with their IBKR contract) |
| Account snapshot (`account.snapshot`) the adapter writes | 3 for Boost. An IRA's, by its example configuration: 6 for the Traditional IRA (total and settled cash, fractional shares; 7 when IBKR gives no settled cash), 6 for the Roth IRA (the same: both IRAs run D7-F; 7 when IBKR gives no settled cash). Boost's engine also reads 4, which its adapter is not yet set to write; 4 is otherwise written only by an IRA adapter configuration still set to it from the retired D7-L (change it to 6 together with the engine configuration), and is found in recorded D7-L logs |
| Record of a refused venue report, broker snapshot or reconciliation (`strategy.input.refused`) the engine writes | 1 |
| Record of a venue report counted before the engine failed (`strategy.input.refused`, with an outcome) | 2 |
| Target-weight configuration schema | 7 for Boost and recorded D7-L logs; 8 for momentum (D7-F, fractional) |
| Decision record (`strategy.targets.decided`) | 10 |
| Fresh-run approval (`operator.run.approved`); version 3 states the starting book, version 4 the incident's retired sale attempts, version 5 the adapter's settlements of its never-sent sales, version 6 an IRA's momentum state, version 7 the orders the incident's Degraded scope names, version 8 each such order's instrument and whether the orders are unknown | 8 |
| Cash movement (`account.cash-movement`) the Flex reader writes; version 2 carries IBKR's transaction ID | 2 |
| IB Gateway, pinned | 10.50.1f |
| IBKR TWS API (`ibapi`), pinned | 10.51.01 |
| IBC, pinned | 3.24.2 |
| Go | 1.27.5 |

## Reading order

1. **Words.** [glossary](glossary.md): every term the manual uses,
   including the three meanings of "reconciled" and the four names one
   account goes by.
2. **The rules.**
   - [boost](boost.md): the joint account's rule end to end, its one order,
     and one Boost day from the data to IBKR.
   - [momentum](momentum.md): the IRAs' rule, the order planner, the hard
     limits in plain words, and one IRA month.
   - [momentum-universe](momentum-universe.md): how the IRAs' engine sees
     the market: the universe snapshot, price histories for the 500 it
     ranks, stocks with no sector label, a held stock with a missing day, a
     cancelled session.
   - [momentum-minimum-lot](momentum-minimum-lot.md): how to read old
     D7-L decisions and skipped trades.
   - [glide-path](glide-path.md): how the IRAs move into bonds as you age.
3. **One day, end to end.** [One Boost day](boost.md#one-boost-day-from-the-data-to-ibkr-and-back)
   and [one IRA month](momentum.md#one-ira-month-end-to-end), each with a
   status table showing which steps are built.
4. **The machinery.**
   - [market-data](market-data.md): fetching, recording and encoding the
     prices the engines read, and the daily data job.
   - [engine](engine.md): the program that decides, how it starts and what
     it refuses.
   - [restart](restart.md): resuming after a crash, and the fresh run you
     approve after anything else.
   - [redelivery](redelivery.md): how an order reaches IBKR exactly once.
   - [order-lifecycle](order-lifecycle.md): reading an order's state
     (committed, released, acknowledged) from the log.
   - [ibkr-adapter](ibkr-adapter.md): what sits between the engine and IBKR,
     what runs today, every stop and the command that settles it.
   - [paper-trading](paper-trading.md): the one mode that sends, and only
     to a paper account.
5. **Safety.**
   - [states-and-kill-switch](states-and-kill-switch.md): Degraded, Halted,
     the kill switch, the margin account's one sale back to 98%, the
     margin-cushion alarm.
   - [reconciliation](reconciliation.md): the morning check of IBKR's
     positions and cash against the engine's book.
6. **Telling you, and your controls.**
   - [alerts-and-dashboard](alerts-and-dashboard.md): the reporter's alerts
     and daily summary, and the dashboard.
   - [operator](operator.md): your kill switch, approval, clearance and
     acknowledgement.
   - [journal-query](journal-query.md): asking a run's log what happened.
7. **The server.** [server](server.md): what runs where, the units and
   timers, configuration and secrets, backups, what you start by hand.
   [mac-mini](mac-mini.md): the Mac mini's rehearsal container, a local
   copy of the server with a real systemd (paper trading runs on the
   server): its four volumes, why the checkout is not on the Desktop, what
   a restart does, what the container may do on your Mac.
8. **Trust.** [parity](parity.md): the check that the Go code decides what
   the backtests decided. [scenario-tests](scenario-tests.md): whole paper
   days, with the data job, the adapter and the real engine on one clock,
   checked in every `make check`, and how to add one.
   [shadow-replay](shadow-replay.md): a new build re-decides every session
   the server has run, before you approve installing it; those recorded
   under the current rules must match.
   [mutation-testing](mutation-testing.md): the weekly run that breaks the
   order path on purpose to find checks no test notices, how to read its
   report and what to do with a survivor.
9. **Runbooks**, for when something has happened (in `docs/runbooks/`):
   - [durable-log](../runbooks/durable-log.md): restarting an engine, a
     refused restart, a build upgrade;
   - [halted-account](../runbooks/halted-account.md): a Degraded or Halted
     account;
   - [reconciliation](../runbooks/reconciliation.md): when IBKR and the
     journal disagree;
   - [margin-warning](../runbooks/margin-warning.md): the joint account's
     margin cushion, and an intraday margin call;
   - [missed-rebalance](../runbooks/missed-rebalance.md): an IRA month
     withheld or stuck;
   - [gateway-login](../runbooks/gateway-login.md): the Gateway will not
     log in;
   - [lightsail-deployment](../runbooks/lightsail-deployment.md): setting up
     the server, and the restart and reconnect drills;
   - [mac-mini](../runbooks/mac-mini.md): creating the Mac mini's rehearsal
     container, or re-attaching to it;
   - last, [first-paper-order](../runbooks/first-paper-order.md): the
     checklist for the first order the program sends to IBKR's paper
     servers.

The plan these chapters build towards is `docs/live-trading/plan.md`; the
decisions are the ADRs in `docs/adr/`. The lessons the Boost dry run taught,
which the momentum slices build in, are in
[`docs/live-trading/lessons-2026-10.md`](../live-trading/lessons-2026-10.md).
