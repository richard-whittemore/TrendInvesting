# Runbook: when reconciliation fails

**If `resolve --run-ended` refuses a repeat of an interrupted report
settlement, stop here.** The message says “line N of .run-ended already
settles input …”. Do not edit any adapter file, run the command again or
start the adapter. Call the supervisor or owner with the message for
[manual reconciliation](../manual/redelivery.md#an-interrupted-report-settlement).
There is no procedure yet to clear this stop.

This is the procedure for when IBKR's figures and the engine's record of an
account disagree: the morning reconciliation found a difference, or the
alert says an account went **Degraded** or **Halted** and names a
reconciliation. It covers the joint account (Boost) and the Traditional
IRA (Momentum) under ADR 0019 as amended and ADR 0026, points 3 to 5.
Both trade on IBKR paper. The Roth IRA is on hold.
Read the whole alert first. It tells you the account's state, what still
goes through and what has stopped.

**None of these accounts has stop orders at IBKR.** Earlier versions of
this runbook were written for a strategy that kept a stop order per
position; that does not apply here. The program's protection is that it
stops ordering, not an order resting at the broker.

> **Status.** Each adapter sends IBKR's positions and cash with the daily
> delivery. Once the engine has an account snapshot, the adapter also sends
> a reading at each start and reconnect. Both engines compare positions.
> Only the Traditional IRA's engine compares cash on the server
> ([reconciliation](../manual/reconciliation.md)). The [first-day
> rehearsal](lightsail-deployment.md#what-was-rehearsed-and-what-was-not)
> checks delivery for both accounts with a stand-in Gateway. Rehearse
> this recovery procedure in paper trading before live money (below).

## First, in every case

1. **Read the alert.** It names what differs (an instrument, the cash, or
   "could not be compared") and the account's whole state. On the public
   ntfy relay it carries no figures: read them in the full alert on your own ntfy
   server, or on the dashboard. A Degraded alert also says what is withheld
   and what still goes, as the table below does.
2. **Know what the state means for this account:**

   | State | What still goes | What has stopped |
   | --- | --- | --- |
   | **Degraded** on an instrument | sells of other instruments, sized from IBKR's latest holding; for the joint account, the one sale back to 98% | every buy; every order on the named instrument |
   | **Degraded** on `total-cash` (only the cash differs) | every sell | every buy |
   | **Degraded** on an order whose instrument is recorded (the alert shows it in brackets after the order) | sells of other instruments; for the joint account, the one sale back to 98% | every buy; every order on the order's instrument |
   | **Degraded** on an order whose instrument is not known (the alert says "every instrument is frozen while an order is named"), or on unknown orders ("orders no record states") | for the joint account only, the one sale back to 98%; no other sell, since the engine cannot tell which instrument to freeze and so freezes every one (fail closed) | every buy; every order on every instrument, until a fresh run you approve clears the incident |
   | **Degraded**, carried into a fresh run with a current approval | Routine sells outside the frozen instruments. Boost alone can still make its one sale back to 98% | Every buy. The engine freezes the named instruments and those of the named orders. If any order lacks a known instrument or `orders_unknown` is true, it freezes every instrument and stops all routine sells |
   | **Halted** | for the joint account only, the one sale back to 98% when Boost's exit fires or the margin alarm is urgent | every other order |

   **Check the approval that carried the incident.** Run
   `journal-query operator <log>` and read the `run-approved` row.
   It names the carried orders. "(each freezing its instrument)" means
   each order's instrument is known and only those instruments are
   frozen. "every instrument frozen while one is named" means at least
   one order has no known instrument (an approval that recorded order
   IDs alone, or a missing or conflicting mapping), so every instrument
   is frozen. "orders no record states (every instrument frozen)" means
   the orders are unknown (`orders_unknown`), so every instrument is
   frozen too. The row prints no schema version.

   **Older logs.** An older approval could not list orders, so its row
   names none. If the alert says "any orders the incident in force named",
   that run's engine may still sell their instruments. Treat them as
   frozen. The alert tells you where to find the orders. To stop routine
   sells, use the kill switch (step 4).

   Carrying that incident from such an IRA log today sets
   `orders_unknown`. All routine sells then stop until you clear it.
   The tool refuses Boost logs that old. An approval at version 7, carried
   from such an older one, could also lose the earlier history: its build
   could list orders but not mark them unknown. If its row lists no orders and an earlier approval
   carried the same incident, [recover](#recover) and clear it before
   restarting. See [An incident whose orders are unknown](../manual/restart.md#an-incident-whose-orders-are-unknown).

   A later matching reconciliation does not bring the account back to
   Normal. Only a fresh run whose approval clears the incident does.
3. **[Acknowledge the alert](../manual/operator.md#acknowledging-an-alert)** so
   it stops repeating. The part after the last `@` in the key must match the
   installed account.
   Acknowledging changes nothing else.
4. **Do not trade by hand while a sale of the program's is working.** If
   you must act at IBKR first, [stop the adapter, then the
   engine](../manual/engine.md#your-instructions-while-it-runs) (stopping the
   Gateway only delays: a released order goes out once it is back the same
   day). The [kill switch](../manual/operator.md#the-kill-switch) stops
   every new order except Boost's one sale back to 98% (ADR 0026, point 3).
   It cancels nothing already at IBKR. Cancel those orders in IBKR's own app.
5. **If the alert or `journal-query refusals` says CONTAINMENT REQUIRED**
   (`unknown-working-sell`): IBKR lists a sell order of the instrument,
   which may be this program's own released sale or one placed elsewhere,
   and the program will not sell beside it. If you came here from
   `journal-query refusals`, read the alert first; if you cannot, treat it
   as blocked.
   - **Approval from this history is blocked** (the alert's text says so, or
     its title says "check IBKR by orderRef first", as in `<account>: sale of
     <instrument> withheld, check IBKR by orderRef first (unknown-working-sell)`;
     the reason in brackets ends it): stop the adapter, then the engine, and
     cancel nothing, since the listed sell may be the program's own earlier
     sale. Check IBKR's open orders and executions by orderRef as the full
     alert says, and raise it; sell nothing by hand. Keep both stopped, start
     no fresh run and never resume the stopped run.
   - **Otherwise:** stop the adapter, then the engine, then at IBKR cancel
     every listed sell, never leaving one to fill (on a flat or short
     holding, or past the part over 98%, its fill oversells); **wait for each
     cancellation to be confirmed.** Then check IBKR's executions and the
     current holding and recalculate before any sale by hand: at or below 98%
     of net liquidation, sell nothing. Write down what you did and why.
6. **Never "fix" the account by editing a number, a log or a file.** The
   engine never copies IBKR's figures to make a difference go away (ADR
   0019). Every repair is something done at IBKR and recorded, or a fresh
   run you approve.

## Find the cause

Read the engine's verdict on the server, from the account's durable log
(`/var/lib/trend-investing/engines/<instance>/<TI_RUN>.log`):

- `grep '"risk.reconciliation.result"' <log> | tail -n 1` shows the last
  verdict: each component (each instrument, and the cash), the book, the
  expected and observed figures, the difference and the events that
  explained it.
- `journal-query refusals <log>` shows the state change and its scope.
  Run it on the server as `sudo -u ti-trader journal-query ...`
  ([server](../manual/server.md)). `journal-query reconcile` fails, saying so
  in words, on a log that is empty, cut short, compared nothing or has fills no
  snapshot has covered; that is not a clean result ([journal-query](../manual/journal-query.md)).

Then compare with IBKR's own records: its activity statement and trade,
order and cash history in Client Portal. Each kind of difference has a
signature:

| What differs | Likely cause | Where to look at IBKR |
| --- | --- | --- |
| A holding, by the size of one of our orders | a fill IBKR made that the engine never recorded (a lost report, or a trade you acknowledged with `sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-late-fill ...`, which is never recorded as a fill) | trade history for that instrument |
| A holding the book does not have, or a different count with no order of ours | a trade placed by hand, outside the program | order history: who placed it |
| A holding gone, or much smaller | IBKR sold it (a margin liquidation, on the joint account), or a corporate action | IBKR's messages; the corporate-actions notice |
| The share count changed with no trade | a split, merger, symbol change or delisting the book did not apply | the corporate-actions notice |
| Only the cash differs (IRAs) | a dividend, interest, a fee, a transfer or a commission the journal did not record | cash activity |
| **Halted, unverifiable** | IBKR's figures could not be read, there was no account snapshot yet to compare with, or a corporate action other than a split or dividend | the Gateway (`docs/runbooks/gateway-login.md`); the corporate-actions notice |

Two things the morning check never sees, so check them yourself:

- **The joint account's cash.** Its adapter still sends an account snapshot
  without cash (`docs/manual/reconciliation.md`, "The joint account's cash"),
  so its cash is not compared, and **margin interest on the joint account is never
  compared**. Nothing will tell you about an unexpected charge: read the
  joint account's monthly statement.
- **A difference that arises during a session** (a fill report lost while
  the market is open). The checks after each fill and before each order
  that ADR 0019 asks for are not built (only the start, reconnect and daily-delivery reconciliations are).

## Recover

**No command records a missed event today.** There is no way to tell the
program "this dividend, fee, interest charge, fill or corporate action
happened": the `operator` tool has four commands (the kill switch, an
approval, a rebalance clearance and an acknowledgement), and none of them
records a market or account event. What you can do is check the difference
at IBKR, write down what you found, and either clear the incident or carry
it into a fresh run. Explaining a difference does not make it the book. The
adapter compares a fresh run's first reading with a book it already has:
the starting book your approval states, or else the latest account
snapshot committed in the chain of earlier runs (its holdings and total
cash, adjusted by the fills recorded since). It withholds a reading that
matches neither, and the account is **Halted** on it. But that latest
snapshot is whatever the old run last committed: the old run keeps
delivering IBKR's readings after a difference arises, so once a batch has
been delivered since a hand trade or a dividend, an approval that states no
book **matches IBKR's changed figures and takes them as the book without
any halt**. For holdings, only a run stopped before any batch was delivered
since the change would halt. A cash posting (a dividend, fee or interest
charge) within the adapter's drift bound never halts, with or without a
later snapshot: the adapter takes it as drift, so you must still explain
it at IBKR and write down what you found (step 1) ([reconciliation](../manual/reconciliation.md)).
So never rely on the halt as a check: explain the
difference at IBKR first, and state the book you checked whenever
something changed that no fill explains. The approval is your attestation,
so it must follow a real check.

1. **Explain every difference at IBKR**, item by item, and write down what
   you found (in the issue for the incident, or your own notes; the
   approval itself holds no free text). If you cannot explain one, do not
   clear: go to step 5 and carry the incident.
2. **Wait for the end of a session** with no order of the program's still
   working at IBKR. Cancel any you decide to end and wait for IBKR to show
   it cancelled.

   **If an IRA rebalance is unfinished** and the run that released the
   orders is still running, leave the adapter running so that the engine
   can record each order's outcome before you stop it.

   If the releasing run has already stopped or a fresh run carries the
   unfinished IRA rebalance, **keep the adapter stopped** and follow
   steps 2 and 3 of [A restart mid-rebalance](missed-rebalance.md#a-restart-mid-rebalance).
   Wait until IBKR shows no open orders (including cancellations pending).
   Match every execution to an accepted fill with `journal-query fills`
   on the releasing run's log. If either record has an unmatched trade
   or an ID is uncertain, do not clear or restart.

   The approval carries the rebalance decision, phase and sorted client
   order IDs of all orders still unfinished at the end of the approved
   log, even if they have ended at IBKR. If the approved run itself
   carried the rebalance, take the IDs from that rebalance in the approved
   log. Look for fills in the earlier log of the run that released the
   orders. The fresh Momentum run never released those orders, so it
   refuses their fills and status reports. It sends nothing more for
   that rebalance and withholds later monthly rebalances
   (`rebalance-in-progress`) until you clear it (ADR 0026, point 5).
   Clearing the reconciliation incident does not clear the rebalance.

   **Before you stop anything, check for an undecided pending cash
   difference.** On the server, list the pending cash reads no later
   result has decided, in the engine's own way (a later result for the
   same input decides it; one for another input does not). The script
   skips only an incomplete last line, which the engine may be writing,
   and stops with an error on any other line it cannot read. Copy the
   script from the rendered page, not from the raw file: in the raw
   `.md` every line of it carries three leading spaces, and Python
   refuses the indented script, while an indented closing `PY` never
   ends the heredoc. If you can only read the raw file (for example with
   `less` on the server), remove those three spaces from every line
   first: the closing `PY` must start its line. Either failure gives an
   error or no output, which under the rule below means keep the engine
   running.

   The script:

   ```
   sudo -u ti-trader python3 - <log> <<'PY'
   import json, sys
   pending = {}
   lines = open(sys.argv[1], "rb").read().split(b"\n")
   for n, raw in enumerate(lines, 1):
       if not raw.strip():
           continue
       try:
           line = json.loads(raw)
       except ValueError:
           if n == len(lines):
               continue
           sys.exit("line %d is not JSON: keep the engine running" % n)
       rec = line.get("record") if isinstance(line, dict) else None
       if not rec or rec.get("kind") != "decision" or rec["envelope"].get("type") != "risk.reconciliation.result":
           continue
       p = rec["envelope"]["payload"]
       if p["classification"] == "pending-cash-read":
           pending[p["input_id"]] = p["reconciliation_id"]
       else:
           pending.pop(p["input_id"], None)
   for k, v in pending.items():
       print("pending", k, v)
   if not pending:
       print("nothing pending")
   PY
   ```

   **Only the line `nothing pending`, with exit status 0, means nothing is
   pending.** A `pending` line, an error, a missing command or no output at
   all means keep the engine running until the Flex reader settles the
   difference (usually the next morning). A run you have stopped cannot be
   resumed to settle it: `operator approve` then refuses any approval that
   states no book.
3. **Stop the adapter, then the engine**, as two commands:
   `sudo systemctl stop ti-adapter-boost` (an IRA's is
   `ti-adapter@<instance>`), then `sudo systemctl stop ti-engine@<instance>`.
   If the first fails, stop there and read the adapter's journal
   (`journalctl -u` and its unit). Stopping only the engine is not enough: an
   order it has released waits in the adapter. The engine writes its journal.
   Leave the adapter stopped until step 7. Keep the log and the journal
   unchanged as evidence (ADR 0018).
4. **To leave the incident behind** (every difference explained), write the
   approval clearing it by its ID. First decide which of two approvals this
   is; they differ in what the fresh run's first reading is compared with:

   - **An unchanged-book approval** states no book. Use it only when
     nothing changed that the log's fills do not explain. The first reading
     is compared with the chain's latest account snapshot, adjusted by the
     fills, and the transfers and costs the Flex reader recorded, since:
     holdings must match share for share, and total cash within 1% of net
     liquidation at the close (the adapter's drift bound, ADR 0019 amended
     2026-10-18; [reconciliation](../manual/reconciliation.md)). A run's
     first cash-stating reading after snapshots that stated no cash must
     match to the cent (the same chapter, "The first cash figure is never
     taken on trust"). A reading that does not match is withheld and the
     account is Halted on it; one that matches, including IBKR's own
     changed figures already committed by the old run, becomes the book.
   - **A changed-book approval** adds `-positions`, `-cash` and
     `-currency USD`. Use it whenever something changed that no fill in the
     log explains: a trade by hand, a transfer the Flex reader has not
     recorded, a corporate action, or a difference you could only explain
     at IBKR. Read every holding and the
     total cash (`TotalCashValue`) in USD at IBKR once no order of the
     program's is still working, and type the approval right after: its
     time is the book's cutoff. List every holding, and give
     `-positions ''` when none are held. `-positions` takes whole shares
     only: if IBKR shows a fraction of a share (a Traditional IRA can hold
     one), don't round it: stop and raise it
     ([operator](../manual/operator.md), "A refused report on a sale"). A
     book stated in another currency is never compared. The book you state
     ends the tracking of any difference before it, so state it only for
     holdings and cash you have checked.

   Either way, the first reading must match the book the fresh run is
   compared with, or it is withheld. `operator` is installed on the server
   ([server](../manual/server.md), "Reading the logs and the kill switch on
   the server"), so write it there, as `ti-trader`, with `-out` naming a
   file in the account's state directory. First define
   [`engine_account`](../manual/operator.md#reading-the-account) and replace
   `<instance>` with `boost` or `trad-ira`.

   ```
   sudo -u ti-trader operator approve -log <latest run>.log -account "$(engine_account <instance>)" -by owner \
     -clear-incident <incident id> -out /var/lib/trend-investing/engines/<instance>/approval-<new run>.json
   ```

   For a changed-book approval, add `-positions 'SYM=shares,...'
   -cash <TotalCashValue> -currency USD` to the same command, and leave out
   `-at`.

   `operator approve` reads the incident's ID, the latch and the sale
   attempt from the log ([operator](../manual/operator.md), "An approval").
   Check that the file name the tool printed matches the log you approved.
   If it says `no approval is written without a stated book`, do what it
   says, then add the book you read after that (the same chapter, "A refused report on a sale").
5. **To restart but stay restricted** (something is not yet explained),
   leave out `-clear-incident`: the approval carries the incident in force,
   in the same state and scope (`total-cash` included), and the new run
   starts under it. Buys stay refused until you clear it in a later run.
   Do not state a book to get past a difference you cannot explain: a
   stated book replaces the unexplained-cash basis and the pending
   difference, which is then no longer tracked
   ([restart](../manual/restart.md)). Without one, the fresh run's first
   reading is compared as in step 4; if it matches nothing it is withheld
   and the account is Halted on it, which is the safe outcome until the
   difference is explained. If the old log ends with a cash difference
   pending a reading of IBKR's statement, `operator approve` refuses any
   approval that states no book (`ends with a cash difference pending a
   reading of IBKR's statement`). That is why step 2 says to check before
   stopping. Once the run is stopped, the only way forward is a book you
   check at IBKR after the transfer or posting and state (`-positions`,
   `-cash`, `-currency USD`): it replaces the pending difference, which is
   then no longer tracked, so use it only when you can explain the
   difference ([restart](../manual/restart.md)). If you cannot, do not
   stop the engine.
6. If the tool warns that the kill switch was engaged, and you still want
   it on: a fresh run starts with it released. [Record it again](../manual/states-and-kill-switch.md#the-kill-switch)
   in the account's inbox before the start (`docs/runbooks/durable-log.md`, "Start a fresh run after
   an earlier one").
7. **Start the fresh run**: `docs/runbooks/durable-log.md`, "Start a fresh
   run after an earlier one", steps 4 and 5, with `-approval` the file from
   step 4 or 5. Once the engine is running, **if the approval carries an
   IRA rebalance**, record `operator rebalance-cleared` with the decision ID
   and **exactly the list of client order IDs** printed by `operator approve`
   before starting the adapter. Start the adapter and check that the engine
   accepted any clearance as in
   [steps 6 and 7 of the stopped-run procedure](missed-rebalance.md#a-restart-mid-rebalance).
8. **Watch the first session** against IBKR before leaving it unattended.
   If the next reconciliation fails again, its alert names what is still
   unexplained: go back to *Find the cause*.

Some cases need one more step before step 4:

- **A missed dividend, fee or interest charge (IRAs):** the account is
  Degraded on `total-cash`; every buy is refused, sells continue. Check the
  item on IBKR's cash activity, then clear with a changed-book approval
  stating the total cash you read in USD (and every holding): no fill or
  journal entry explains that posting. An unchanged-book approval takes a
  posting within the adapter's drift bound as drift, never halting on it;
  one beyond the bound halts the reading, or, if the old run already
  committed a snapshot after it, is taken as the book unchecked. Two items that cancel each other
  out (a fee and a credit of the same amount) leave the total unchanged and
  are never detected: the statement is the only check.
- **A fill IBKR made that the engine never recorded:** check the trade at
  IBKR. For an IRA, an order with no final report also holds the next month
  back (`rebalance-in-progress`). Do not clear an order that traded at IBKR when
  its fill is not in the log: there is no tested procedure, so ask the
  developer (`docs/runbooks/missed-rebalance.md`, "A stuck rebalance").
- **A trade by hand:** decide whether to keep it or undo it at IBKR (with
  the kill switch on, and nothing of the program's working). No fill of it
  is recorded, so the fresh run needs a changed-book approval stating what
  IBKR then holds: an unchanged-book approval either halts on a reading
  that matches no earlier book, or, if the old run already committed a
  snapshot after the trade, accepts IBKR's figures unchecked. The next
  decision trades from that stated book.
- **A corporate action other than a split or dividend** (a merger, a
  delisting, a symbol change): the account is Halted, unverifiable. Check
  what IBKR now holds for that stock. There is no way to record the action
  for the program; clear once the holding is understood, with a changed-book
  approval stating the holdings and cash you read. For an IRA, the
  next rebalance sells what the rule no longer targets.

## If the system itself is silent

If the reporter's "no sign of life from the engine" alert fires, or you
notice nothing has come for a day, the engine is down or stuck and cannot
report its own state. If the whole server is down, the outside heartbeat
(Healthchecks, `docs/manual/server.md`, "The outside heartbeat") pages you
when the reporter's pings stop; if you have not set that up yet, nothing will
tell you.

1. Look at each account in IBKR's own app. These accounts have no stop
   orders at IBKR, so nothing there protects them: for the joint account,
   check Excess Liquidity first, and act in IBKR's app if it is falling
   (`docs/runbooks/margin-warning.md`).
2. On the server, `systemctl status ti-engine@<instance>` says whether the
   engine crashed or was stopped. A crash is resumed; anything else is a
   fresh run you approve (`docs/runbooks/durable-log.md`, "Restarting an
   engine"). Either way the engine comes back **in the state it was in**:
   a Degraded or Halted account stays so.
3. The adapter sends its reconciliation at a start only once the engine
   holds a book: a fresh Boost run holds none until its first delivered
   file, and with no market data delivered nothing is compared at all. Until
   then, compare IBKR's positions and cash with the journal yourself. The
   adapter does stop at start on an open order or a trade no released order
   explains, but the engine's reconciliation does not compare open orders:
   check those against the journal yourself.

## Before live money

- Rehearse each row of *Find the cause* in paper trading, by deliberately
  creating that difference, and time the recovery through `operator
  approve` and a fresh run.
- Install and set up the reporter on the server so that alerts reach both
  channels, and prove that a Degraded or Halted alert repeats until it is
  acknowledged, at the interval the server actually runs the reporter
  ([server](../manual/server.md)).
- Prove the outside heartbeat pages when the reporter stops (the test in
  `docs/manual/server.md`, "The outside heartbeat"), and that a stopped engine
  or adapter unit pages within minutes (`systemctl kill --signal=SIGKILL
  ti-engine@boost` in paper).

## What is not built yet

- The reconciliations after each fill, before each order and on a timer
  (ADR 0019); the start, reconnect and daily-delivery ones are built.
- Running the comparison of open orders (it is written, but the engine does not
  run it), and the joint account's cash on the server (the engine compares it,
  but the adapter is not switched to it).
- Any command that records a missed fill, dividend, fee, interest charge or
  corporate action.
- Matching each cash item with IBKR's own activity rows, rather than one net
  total.
