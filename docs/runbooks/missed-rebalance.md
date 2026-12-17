# Runbook: a missed or stuck rebalance (momentum IRAs)

Each IRA rebalances once a month: at the close of the month's last session
the engine decides the month's targets, sends the sells at the next open and
the buys once every sell has finished (ADR 0026, points 1 and 2, "IRA
execution"). Every decision time records one `strategy.targets.decided`,
decided or withheld with a reason, so a month is never skipped silently
(ADR 0026, point 1). A "missed" rebalance is one of these:

| What `journal-query` shows | Reason | What it means |
| --- | --- | --- |
| withheld `missing-bars` | a held or targeted instrument had no bar in the decision session, or the decision session never closed | the market-data step did not deliver; nothing was ordered |
| withheld `stale-account-snapshot` | no account snapshot as of the close | the adapter did not deliver IBKR's account; nothing was ordered |
| withheld `missing-universe` | no universe snapshot for the session | the market-data step did not record the ranking; nothing was ordered |
| withheld `rebalance-in-progress` | an order of the previous rebalance is still not finished | the previous month is stuck; nothing more is sent until you clear it |
| decided, but orders refused | a hard limit, the kill switch, Degraded or Halted | `halted-account.md` or the kill switch |

Find it: `journal-query orders -account <IBKR account ID> <durable log>` and
`journal-query refusals -account <IBKR account ID> <durable log>`; the decision's
detail names the instrument, session or order.

## A withheld month (missing bars, snapshot or universe)

Nothing was sent, so there is nothing to undo. Fix the feed (the market-data
step's log, or the gateway: `gateway-login.md`). The rule decides again at the
next month's decision time; there is no catch-up rebalance mid-month (ADR
0026, point 1: one decision per decision time). If you want the month's
targets now, trade by hand at IBKR. The next decision then starts from the
holdings IBKR reports.

## A stuck rebalance (rebalance-in-progress)

The clearance has one rule (ADR 0026, point 5; `OrderReports.Clear` in
`internal/event/order_reports.go`). It must name the decision of the
rebalance in progress and **exactly** the orders of that rebalance that are
not finished in the engine's log, no more and no fewer. An order is finished
in the log once the log holds IBKR's final report on it (filled in full,
cancelled or rejected) or its retirement. So every order you leave out must
already be finished in the log. IBKR showing an order gone is not enough:
the report of its end must have reached the log. The engine refuses a
clearance that names a finished order, leaves out an unfinished one, names
another decision or another account, or comes when nothing is in progress.

1. **Find the orders the log still counts as open**: in `journal-query
   orders`, the orders of the previous decision (its tag is
   `targets-decided:<account>:<close time>`) with no final report and no
   retirement. These are the orders to name, and no others. Take the
   decision and the order IDs from that output, or from the clearance
   `operator approve` printed.
2. **Deal with each at IBKR**: cancel it, or confirm IBKR shows it finished
   or gone. Wait until IBKR shows none of them working. If IBKR ended one of
   them, give its report time to reach the log with the adapter running, then
   run `journal-query orders` again. An order whose end the log now holds is
   no longer open, and naming it is refused. Clear only what is still open.
   Once an order is cleared, a later IBKR report on it is refused and stops
   the adapter ([operator](../manual/operator.md), "A rebalance clearance").
3. **Clear the rebalance**, naming the decision and every open order, in
   ascending order or not (the tool sorts them):

   ```
   sudo -u ti-operator operator rebalance-cleared -inbox <inbox> -account <IRA> \
     -decision targets-decided:<account>:<close time> \
     -orders <client order id>,<client order id> -by owner -detail "cancelled at IBKR"
   ```

4. **Check it took**: `journal-query operator <log>` shows the clearance; if
   the engine refused it, a `<file>.refused` note in the engine's notes folder (`operator-notes`, beside the inbox) says which
   orders are open. The engine reads the inbox only before its next input from
   the adapter, so wait for one. If it was refused, run `journal-query
   orders` again and record a new clearance naming exactly the orders the
   note lists. The rest of that rebalance (its buys, if they were still
   waiting) is never sent; the next decision time decides afresh from IBKR's
   holdings.

A cleared **sell** that IBKR never reported ended stays counted as being
sold until a fresh run, so the next month-end would hold back that holding's
exit ("A sell held back", below). Once IBKR shows no open order, start a fresh
run before then.

If the sells finished but the buys never went, the account holds cash until
the next decision time. Buy by hand if you want the targets sooner.

## A sell that ended without filling in full

The page `<instance>: sell of <instrument> ended <how>, <n> shares still held`
comes once for a sell that IBKR cancelled or rejected, that part-filled and
then ended, or that was retired as never sent
([alerts](../manual/alerts-and-dashboard.md), "What pages for an IRA"). The
order is no longer working, so the rebalance is not stuck and there is
nothing to clear for it; the unsold shares stay held. What the buys did
follows the rule in [momentum](../manual/momentum.md) (ADR 0026, points 2
and 5): after a cancelled or rejected sell they are planned once every sell
has finished, on the cash available without that sale's proceeds. Orders go
out only within their session's regular hours, and sending ends 5 minutes
before the close (the owner's decision of 2026-12-10; ADR 0026, amended
2026-12-10), so when the last sell ended by IBKR's end-of-day cancel, or its
report reached the engine within 5 minutes of the close, the buys it releases
are retired as session over, never sent: nothing is
bought and the cash waits for the next month-end (the page says so once the
retirements are in the log). After a
retired sell the rebalance's buys never start and the cash waits for the next
month-end; and once `operator rebalance-cleared` has ended the rebalance's
remaining sells, its buys are never planned and the cash waits for the next
month-end.

If the page's title ends `shares unsold at its end; a later rebalance has
since been decided`, it reached you only after the account's next month-end
was decided from IBKR's holdings. The share count is as of the sell's end, so
check the actual position at IBKR before step 1: there may be nothing left to
decide.

If you followed the still-working page and cancelled the order at IBKR
yourself, this page is that cancellation arriving: carry on below.

1. **Decide.** Leaving the shares is safe: the next month-end decides
   afresh from IBKR's holdings and sells them then if the rule no longer
   targets them. To sell them now, go on.
2. **Stop the account's adapter, then its engine**, as the page says
   (`sudo systemctl stop ti-adapter@<instance>`, then
   `sudo systemctl stop ti-engine@<instance>`). A trade by hand while the
   engine runs is an unexplained difference at the next reading
   ([reconciliation](reconciliation.md)).
3. **At IBKR**, confirm no open order exists for the account from any
   client, including cancel-pending orders, and check the actual position.
4. **Sell by hand.** Wait until that order has filled or been cancelled.
5. **Record it with a fresh run**, as "A restart mid-rebalance" below says:
   `operator approve -log <the latest log>` with the post-sale book, then
   start the fresh run with that approval. If the approval states a
   rebalance still in progress (a buy or another sell of it was still
   working when you stopped the engine), deal with those orders at IBKR and
   record the clearance the tool printed with `operator rebalance-cleared`.
   If it states none, there is nothing to clear.

To buy the targets a retired sell, or buys retired as session over, left
unbought, buy by hand in the same stop, trade and fresh-run sequence.

## A sell held back

The page `<instance>: sell of <instrument> held back, <n> of its <m> shares
counted as already being sold` means the month-end wanted to sell or trim a
holding, but counts those shares as already being sold and never sells a share
twice (ADR 0026, point 2.5). No order of the run is known to be working, so
the count is a sell you placed by hand that IBKR lists as open, or a sell you
cleared that IBKR never reported ended. With the engine Normal, the month's
other sells and its buys go ahead within the cash.

**First, is the engine Degraded or Halted?** The page says so as of when it
was sent; the dashboard shows the state now.

- **Halted, or Degraded on this instrument** (by name, through an order on
  it, or through an order whose instrument is not known): clear that incident
  first, with [halted-account](halted-account.md). The gate refuses this sell
  while the incident stands, and a fresh run whose approval does not clear it
  carries it in force (ADR 0019): the count is released but the sell still
  does not go. The fresh run that clears the incident is also the one that
  releases the count, so one run does both: do steps 1 to 4 below within that
  runbook's *Recover*, and at step 5 add `-clear-incident <incident id>`.
- **Degraded on other instruments only, or on cash only**: the gate refuses
  the month's buys and the frozen instruments' orders, not this sell. The
  steps below release it as they stand, but until that incident is cleared the
  sell goes only when IBKR's latest snapshot, its holdings and open orders both
  readable, sizes it. The gate refuses it as `broker-holding` when the
  latest snapshot is missing or unreadable, or shows fewer shares free to sell,
  and as `stale-broker-snapshot` when that snapshot is readable but not fresh. The buys wait for the incident to be cleared.

1. **Check IBKR** for an open sell of the instrument from any client,
   cancel-pending included, and the shares held.
2. **If one you placed by hand is open**, let it fill or cancel it. It stops
   being counted once IBKR's snapshot no longer lists it, and the next
   month-end decides afresh.
3. **If none is open and the sell ended**, start a fresh run to release the
   count: resuming the stopped run keeps it. Stop the account's adapter,
   then its engine, as the page says.
4. **To sell the shares now**, with both stopped and no order open, sell them
   by hand and wait until that order has filled or been cancelled. Otherwise
   the next month-end decides afresh.
5. **Start a fresh run** with `operator approve -log <the latest log>`, stating
   the book as it then is, and clearing a Halted incident, or one Degraded on
   this instrument, as above.

Acknowledge the page with the key it ends with. That stops the repeats; it
does not release the count. The page belongs to the run's own log, so once the
reporter reads a fresh run's log it sends no more repeats, even if that run
carries the incident in force. A Pushover page already ringing is not
cancelled: it rings every 60 seconds until you acknowledge it in the app or 30
minutes pass. Its GitHub issue stays open unless the reporter saw your
acknowledgement in the old run's log; close it yourself. If a later month-end
holds the sell back again, a new page comes, and it names the state that run is
in.

## A restart mid-rebalance

A crash is resumed from the durable log and carries on where it was (ADR
0027). A fresh run (you stopped the engine, a reboot, a new build) starts with
no record of the previous run's orders, so the engine holds it instead: a
restart mid-rebalance sends nothing for that decision time until you clear it
(ADR 0026, point 5).

1. Write the approval with `operator approve -log <the latest log>`. If that
   log ends mid-rebalance, the approval states the rebalance, its phase and
   its orders not finished, and the tool prints them and the clearance to
   record ([operator](../manual/operator.md), "An approval"). The engine
   refuses an approval that states none, or another rebalance, so the fresh
   run cannot start as if nothing were working. If the tool says
   `no approval is written without a stated book`, the engine refused a report from IBKR that may be about
   a sale: do what it says at IBKR now, not at step 3, then add the book you
   read after that ([operator](../manual/operator.md), "A refused report on a
   sale").
2. Start the fresh run with that approval. Every month it decides is
   withheld as `rebalance-in-progress`, nothing planned, while the rebalance
   stands.
3. At IBKR, cancel each order still working, or confirm it finished, then
   record the clearance the tool printed (`operator rebalance-cleared
   -decision <decision> -orders <id,...>`), naming exactly those orders. The
   fresh run's log holds no report on them, so the clearance must name
   every order the approval stated, none left out, and is refused if its list
   differs. The next decision time decides afresh from IBKR's holdings.

Better still, when you can choose the moment, stop an IRA's engine only once
every order of the rebalance has finished: then the approval states none in
progress and nothing is held.

## Rehearsing a month

The [Phase 3 gate](../live-trading/plan.md#9-phases) is **one real
month-end decided cleanly plus one rehearsed month replayed through the
server with `-as-of`** (2026-10-28 owner decision). Record both halves in
[the checklist](ira-drill-checklist.md); a withheld decision is a failed
attempt, never a quiet pass (lesson L11). Richard signs the gate.

Use the installed, stamped engine and the same dry-run configuration/build
as the recorded month. The recorded stream must include the calendar with
the following session, warm-up bars/histories, universe, account snapshots
and marks. Use the engine's **durable `.log`**, which has all these inputs;
the market-data job's stream alone lacks the account and marks. Broker snapshots, Flex inputs, the run approval and owner instructions
(including page acknowledgements) are replayed in their recorded delivery order.
Keep the earlier durable logs beside the source when its approval names a
previous run: the command copies that history privately for the engine to
validate the unchanged approval. A `.journal`
without durable input records is not a replay source.

In the commands below, replace the example close with the recorded month's
actual NYSE close (UTC, including early closes) and `recorded.log` with its
path. Set `ira=roth-ira` for the Roth. Run in a shell with `set -euo pipefail`.
Stop the adapter first and the engine second, then freeze the input by
copying it. Leave their logs, inbox, notes and `run.env` intact:

```bash
ira=trad-ira
sudo systemctl stop "ti-adapter@$ira.service" "ti-data@$ira.timer"
sudo systemctl stop "ti-engine@$ira.service"
sudo -u ti-trader /usr/local/libexec/trend-investing/ira-replay.sh \
  "$ira" 2025-01-31T21:00:00Z "/var/lib/trend-investing/engines/$ira/recorded.log"
```

Expected lines (evidence suffix is unique for every attempt):

```text
Evidence: /tmp/ira-replay-<unique>
2025-01-31T21:00:00Z strategy.targets.decided decided
Replay gate: PASS (owner must still sign the real-month half)
```

The script passes the recorded run start through `-as-of`, supplies its
recorded approval through `-approval`, replays every committed input, and
waits synchronously for each engine reply. The requested close selects the
decision to compare, never filters input timestamps: an after-close broker
reading can arrive before its close-stamped account snapshot. Each record
and commit must match the durable hash chain; an uncommitted tail is retained
as evidence and never replayed. The installed configuration hash and strategy
version must match the recording. It refuses a running or starting systemd
engine unit, an unknown unit state, an existing live socket (even stale), and
any configuration outside momentum dry-run. It starts no adapter and releases only `send=false` orders.
Every run gets a new private socket, log and journal under `TI_TEST_SOCKET_DIR`
when set, otherwise `/tmp`; it never
uses the original run's output folders or operator inbox. The byte-for-byte
input copy, configuration, durable replay log, journal and engine output
stay there on success or failure. Preserve the folder in private durable
storage before `/tmp` is cleared. No command prints an IBKR identifier.

The reader retains compact committed-input offsets and only the selected
rebalance's decisions; payloads are streamed through the evidence copy and
replay (lessons-2026-10.md L1).

A reducer input refusal leaves this gate pending. The durable format stores
input/decision groups but no original reply status or refusal message
(`internal/journal/recorder.go`, `record`; ADR 0027). A refused input and a
successful input that emitted no decisions can therefore have identical
recorded groups. Replay cannot verify that a refusal reproduces the original
outcome from this source alone, and reports that limitation. The fake-venue
drill can check its specifically declared refusal; a historical replay has
no such independent expectation. Verifying historical refusals requires
persisted outcome evidence before this restriction can be lifted.

A withheld attempt instead prints, for example:

```text
2025-01-31T21:00:00Z strategy.targets.decided withheld insufficient-trend-history
```

It exits nonzero, retains evidence, and leaves the gate pending. A decided
month with withheld picks or refused orders under that decision's rebalance tag also fails.
A withheld recorded decision fails with `recorded run withheld: <reason>`
before field comparison. The command compares the selected decision, all its
plans and its releases/refusals field by field against the recording, ignoring
envelope run identity and sequence. Client order IDs are normalized through
a one-to-one mapping shared by plans, outcomes and references; missing IDs,
collisions and broken references fail. It prints the first difference and fails
if any field, order or count differs. PASS appears only after the child exits
cleanly and the durable output passes comparison. This
replay never repairs a missed real month and does not prove fractional
adapter/reporting readiness (M6b). Return the production instance via a
**fresh approval** and the restart procedure in [durable-log.md](durable-log.md#restarting-an-engine),
then start its data timer and adapter; never reuse the old `run.env` after a
deliberate stop. Run the same-day IRA probe before leaving (lesson L10).

## Restart and missed-rebalance drill with a fake venue

A normal dry-run completes its sells and buys at the same close using
synthetic cancellations (ADR 0026 point 2); stopping it cannot leave sells
working. Use the isolated fake below to exercise the real paper-mode engine
and operator CLI **without an adapter or broker connection**. Do this before
any IRA paper order; keep the production IRA units stopped as above. Do not
change their mode or start a paper adapter. The real account remains No
Borrow Margin and needs fractional trading enabled before M6b/paper.

From the installed repository checkout containing the synthetic fixture,
run this exact command on the server. The driver requires root only to run
the engine as `ti-trader` and the operator as `ti-operator`, preserving the
inbox's security boundary. It creates entirely private state under `/tmp`.

```bash
sudo python3 deploy/rehearsal/ira-drills.py --interactive
```

Expected lines, in order:

```text
Evidence: /tmp/ira-drill-<unique>
STOPPED: sells working; buys not released
```

The driver uses a synthetic paper-only identity (the required DU prefix plus
a word, never a real account number). The fake feeds the synthetic January month with SHY held (a bond ETF the rule never picks, so it is sold), stops its engine
with SIGTERM after sells are released and before it gives any sell terminal
report (the buys are still waiting), then runs:

```bash
sudo -u ti-trader /opt/trend-investing/bin/operator approve \
  -log <evidence>/restart/run.log -account <printed-synthetic-account> -by owner \
  -positions SHY=10 -cash 10000 -currency USD \
  -out <evidence>/approvals/approval.json -at 2025-01-31T22:00:00Z
```

The fake records no reconciliation of its readings, so every approval states its unchanged book (SHY=10, cash 10000). Expect `ends mid-rebalance`, `sells-working`, the stated book (`holdings SHY 10, total cash 10000 USD`) and the exact decision and open
client order IDs. It starts a **fresh** engine with `-approval` naming that
file (never `-resume` for a deliberate stop), replays January and checks:

```text
HELD: rebalance-in-progress; no orders released
```

The reconnected fake feeds January's cancellation reports to the fresh engine
before clearance. The engine records and refuses these as orders this run
never released; the driver verifies that refusal and continues the input
sequence. It prints `RECONNECTED: old sell cancellations reported and refused
as never released by this run`. SHY=10 and cash=10000 remain unchanged. In a second owner shell, run **the complete command printed by
the driver**, with its actual evidence path and exact order list. Its form is:

```bash
sudo -u ti-operator /opt/trend-investing/bin/operator rebalance-cleared \
  -inbox <evidence>/restart/operator -account <printed-synthetic-account> \
  -decision <printed-exact-decision> \
  -orders <printed-exact-order-list> -by owner \
  -detail 'fake venue confirms cancelled; no broker connection' \
  -at 2025-01-31T22:01:00Z
```

Only Richard records this server-drill clearance. Return to the first shell
and press Enter. The driver resumes the **fake feed**, checks the clearance
was journalled and has no `.refused` note, feeds February, and compares its
targets, plans and release/refusal payloads against an on-time run over
identical inputs, after both runs finish February's sell and buy phases.
Missing, changed or refused buys fail the comparison. The fake
cancels every released order; nothing fills or changes holdings/cash. Expected:

```text
CLEARED: operator.rebalance.cleared recorded
RECOVERED: next month equals on-time targets and orders; no old buys
FAKE ONLY: no adapter or broker connection
```

Both runs must end with `operator approve` reporting `no rebalance in
progress`. Clearance abandons January's remaining buys; it does **not**
catch up January. February decides afresh. For a missed real month caused
by missing inputs, follow "A withheld month" above: fix the feed and wait
for the next decision time, or trade by hand after reconciling at IBKR.
Never backdate a production feed or insert synthetic facts into it.

The container runs the same driver without `--interactive`, against only
its fake, with these focused tests (no real account or market data):

```bash
TMPDIR=/tmp python3 -m unittest discover -s deploy/rehearsal -p 'test_ira*.py'
```

The replay test records the synthetic month through the real engine with
an approval, broker readings, Flex inputs and an owner acknowledgement, then
replays that committed log. `ira-stream.py --month-fixture` publishes a
complete synthetic stream atomically; its default mode remains the
non-decision warm-up. Preserve the evidence, record dated PASS/FAIL rows, restore the
production instance by fresh approval, and perform the same-day probe.
Gateway restart, logged-out pages, withheld-rebalance pages and real
month-end observations remain Richard's server checks (lessons L4/L10/L11).
