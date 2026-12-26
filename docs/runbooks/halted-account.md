# Runbook: a halted or degraded account

When the risk gate takes an account out of Normal (ADR 0019, as amended;
ADR 0026, point 3) it records a `strategy.engine.state` decision and the
reporter sends an urgent alert ([alerts-and-dashboard](../manual/alerts-and-dashboard.md)).
**Degraded** freezes the instruments it names: no buys, and sells only on
other instruments. **Halted** freezes the whole account. In both, the
margin account's one sale back to 98% may still go. What each state stops is in
[states-and-kill-switch](../manual/states-and-kill-switch.md). Leaving either
is never automatic: it is this procedure, and it ends in a fresh run you
approve.

## First, in every case

1. **Check whether approval from this history is blocked, before you cancel,
   sell or approve anything.** Read each urgent alert of this account's in
   full, on your private ntfy server or the dashboard: Pushover shows only
   the title ([states and kill switch](../manual/states-and-kill-switch.md#selling-by-hand-safely),
   "Selling by hand safely"). It is blocked if the alert's text says
   approval from this history is blocked, or its title says "check IBKR by
   orderRef first", as in
   `<account>: sale of <instrument> withheld, check IBKR by orderRef first (<reason>)`
   or `<account>: sale back to 98% refused, check IBKR by orderRef first (<instrument>)`
   ([alerts and dashboard](../manual/alerts-and-dashboard.md)). If you cannot
   read the alert, treat it as blocked, as `reconciliation.md`, "First, in
   every case", step 5 does. Blocked history belongs to the account's log,
   not to one alert: **if any of the account's urgent alerts is blocked, the
   rest of this runbook is not for this account**, whatever its other alerts
   say. Follow the blocked page alone. A broker listing could name an
   earlier sale of the program's, which may have reached IBKR
   ([restart](../manual/restart.md), "A listing that could name the sale").
   Cancel nothing, sell nothing by hand, write no approval and start no fresh
   run. Where the program will not make the sale, stop the adapter, then the
   engine, and keep both stopped; where it can still make its sale, take no
   stop or sale step. The page tells you which: a blocked page names the stop
   only where the program will not make the sale
   ([alerts and dashboard](../manual/alerts-and-dashboard.md), "Where alerts
   go"). If you cannot read one of the account's alerts, no page tells you
   which: stop the adapter, then the engine, and keep both stopped, as
   `reconciliation.md`, "First, in every case", step 5 does for a blocked
   alert. If the account's pages differ, the stricter one decides: when any
   blocked page names the stop, or any alert cannot be read, stop both and
   keep them stopped. In every case,
   check IBKR open orders and executions by orderRef for the earlier sales
   the alert names, and raise it. No fresh run can be approved
   from this log
   ([states and kill switch](../manual/states-and-kill-switch.md#selling-by-hand-safely),
   "Selling by hand safely", step 6).
2. **Do not trade by hand while a sale of the program's is working.** If you
   must sell at IBKR, stop the adapter, then the engine, first, as the manual's
   "Selling by hand safely" says (`docs/manual/states-and-kill-switch.md`):
   the kill switch does not stop the sale back to 98%. To investigate
   without trading, use [the switch command for this
   account](../manual/states-and-kill-switch.md#the-kill-switch) and
   [check acceptance](../manual/operator.md#checking-the-switch). If unsure,
   and only once step 1 found the history not blocked, stop the adapter
   first, then the engine, then check and cancel working orders in IBKR's
   own app.
3. **Read what happened.** On the server:
   - `journal-query refusals <durable log>`: the refusal that moved the
     account, its reason and detail, and the `engine-state` row naming the
     state and its scope;
   - `journal-query orders <durable log>`: every order planned, released,
     refused or retired, and what IBKR reported of it (a Boost `retired` row
     is not proof the order stayed off IBKR: check IBKR by orderRef);
   - `journal-query operator <durable log>`: the kill switch and any approval
     the run started from.
4. **Note the incident's ID**: the ID of the first `strategy.engine.state`
   record out of Normal in this run, or the incident the run's own approval
   carried in force. `operator approve` reads it for you (below).
5. **Check the sale back to 98%** (margin account only): whether it was
   planned and released (an order with sale figures in `journal-query
   orders`), or withheld (`sale-withheld` in `journal-query refusals`). A
   withhold with reason `broker-values-unreadable` or `unknown-working-sell`
   counts as the attempt: the program will not try again, so the next step
   is yours. For `unknown-working-sell` that is to cancel every listed sell
   and recalculate from IBKR's executions and holding before any sale by
   hand, selling nothing at or below 98%. The reporter tells you so with the urgent alert
   `<account>: sale of <instrument> withheld, sell by hand (<reason>)`, or
   for `unknown-working-sell`
   `<account>: sale of <instrument> withheld, check IBKR before any sale (<reason>)`
   ([states and kill switch](../manual/states-and-kill-switch.md), "The sale
   back to 98%"); sell as "Selling by hand safely" in that chapter says. If
   approval from this history is blocked, the alert is
   `<account>: sale of <instrument> withheld, check IBKR by orderRef first (<reason>)`
   instead, and step 1 applies; it applies too whenever any other urgent
   alert of the account is blocked, whatever this one says. Sell nothing, check IBKR by orderRef as its full
   text says, and raise it.

## Find the cause

| Reason in the refusal | Usual cause | Where to look |
| --- | --- | --- |
| `undecided-order` (Halted) | an order that names no recorded decision: a defect in this program's order path | stop here and open an issue; do not clear until it is understood |
| `broker-holding`, `sell-exceeds-holding` (Degraded) | a sell larger than the holding: a hand trade, a corporate action, or a fill the journal has not seen | IBKR's positions against `journal-query positions` |
| `order-size`, `order-count`, `margin-exposure`, `ira-exposure`, `insufficient-cash` (Degraded) | an order outside a hard limit (ADR 0026, point 3) | the decision and the account snapshot it was sized from |
| `price-band`, `unvalued-holding` (Degraded) | a price the gate cannot trust: a gap, a stale or missing mark | the bar and mark for that session |
| `missing-mark` (Degraded, except an IRA buy) | a price the gate cannot trust. Boost, and any IRA order other than a buy: the order is refused and the account goes Degraded, as for `price-band`. An IRA buy: the missing mark alone withholds only that pick, and the gate still checks the other limits, so another breach can still degrade the account (ADR 0026, amendment of 2026-10-29, `internal/risklimit/risklimit.go`) | Check the session's mark. Look for the corresponding `engine-state` row in `journal-query refusals` before concluding the account went Degraded. |
| `reconciliation-unexplained`, `reconciliation-unverifiable` (an `engine-state` row) | IBKR's positions or cash differ from the journal, or could not be compared | `reconciliation.md`, *Find the cause* |

## Recover

1. **Wait for the end of a session**, with no order of the program's still
   working at IBKR (cancel any you decide to end, and wait for IBKR to show
   it cancelled).
2. **Reconcile** positions, cash and open orders against the journal
   (`reconciliation.md`, *Recover*). Explain every difference; never edit a
   number to make it match.
3. **Stop the adapter, then the engine**, as two commands:
   `sudo systemctl stop ti-adapter-boost` (an IRA's is
   `ti-adapter@<instance>`), then `sudo systemctl stop ti-engine@<instance>`.
   If the first fails, stop there and read the adapter's journal
   (`journalctl -u` and its unit). Stopping only the engine is not enough: an
   order it has released waits in the adapter. The engine writes its journal.
   Start the adapter again only after the fresh run's engine is running.
4. **Write the approval** from the stopped run's log. To leave the incident
   behind, clear it by its ID. First define
   [`engine_account`](../manual/operator.md#reading-the-account) and replace
   `<instance>` with `boost` or `trad-ira`.

   ```
   sudo -u ti-trader operator approve -log <latest run>.log -account "$(engine_account <instance>)" -by owner \
     -clear-incident <incident id> -out approval-<new run>.json
   ```

   To restart but keep the account restricted (you have not finished
   reconciling), leave out `-clear-incident`: the approval carries the
   incident in force, in the same state and scope, with whether its sale was
   attempted, and the new run starts under it.

   If the tool says `no approval is written without a stated book`, the
   engine refused a report from IBKR that may be about a sale: do what it says, then add the book you
   read after that ([operator](../manual/operator.md), "A refused report on a
   sale").
5. If the tool warns the kill switch was engaged, and you still want it on,
   [record it again now](../manual/states-and-kill-switch.md#the-kill-switch).
   A fresh run starts with it released. Check acceptance after the first input.
6. **Start the fresh run** as `durable-log.md`, "Start a fresh run after an
   earlier one", steps 4 and 5, with `-approval` the file from step 4.
7. **Watch the first session** against IBKR before leaving it unattended.

## What can go wrong

- **The approval is refused for the sale attempt**: the log records an
  attempt of the incident's sale and the approval says it was not attempted.
  Write the approval with the tool, without `-sale-attempted`: it reads the
  attempt from the log and carries it attempted. The flag is refused when the
  log already records the attempt; it is only for an incident whose hand sale
  the log does not record, with the book after the sale (step 6 of "Selling
  by hand safely", `docs/manual/states-and-kill-switch.md`).
- **The approval is refused for the incident**: you named an incident that is
  not the one the log ended in, or tried to carry it looser (Degraded when
  the log ended Halted, or on fewer instruments). A restart never loosens
  the state (ADR 0019, amended 2026-09-24).
- **Halted again at the first session**: the cause is still there. Stop,
  and start again from *Find the cause*.

## Before live money

Rehearse this in paper trading (plan.md section 9, phase 4) before an
account goes live: a broker difference that degrades the account, handled
end to end through `operator approve` and a fresh run.
