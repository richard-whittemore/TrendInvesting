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
in the log once the engine accepts fills for all its shares, a cancellation,
a rejection or a retirement. So every order you leave out must
already be finished in the log. IBKR showing an order gone is not enough:
the report of its end must have reached the log. The engine refuses a
clearance that names a finished order, leaves out an unfinished one, names
another decision or another account, or comes when nothing is in progress.

These steps are for a run that is still going. If you have already stopped
the engine, or this run's approval carried the rebalance in from an earlier
run (its orders are in that run's log, not this one's), use "A restart
mid-rebalance", below.

1. **List the orders the log still counts as open.** Run both:

   ```
   journal-query orders -account <IBKR account ID> <durable log>
   journal-query fills -account <IBKR account ID> <durable log>
   ```

   In `orders`, find the `planned` rows with the rebalance tag
   `targets-decided:<account>:<close time>`. Read `client_order_id` in each
   `released` note. If you cannot tell which releases belong to that tag,
   check the tag and ID in `risk.order.released` in the log.

   For each ID, check IBKR's open orders and executions. Match IBKR's order
   reference to `client_order_id` and each execution ID to `fill_id` in
   `fills`. Check the shares on each execution. Count each execution once,
   only where `engine` says `accepted`. Use the absolute quantity for sells.
   Two orders can trade the same stock on the same side.

   An order has ended in the log when those shares cover the full release,
   or the engine accepted a `lifecycle-canceled`, `lifecycle-invalid` or
   `retired` report for that ID. The ID is in the report's note. Check
   [the log for a refusal](../manual/engine.md#a-venue-report-the-engine-refuses)
   before relying on an end report. `orders` alone shows neither fills nor
   whether the engine accepted that report.

   **Never clear an order while attribution is uncertain.** If an ID is
   missing, a fill says `refused` or `not recorded`, or the records disagree,
   do not clear. Check the reason and reconcile with IBKR. Ask the developer
   if you cannot account for every execution.
2. **Check for live buys before you cancel anything.** If every sell of the
   rebalance has ended and IBKR is still working **any** of its buys in today's
   session, the buys are live, not stuck: **do not cancel or clear any order.**
   Let them finish, and stop here. If an order is still open in the log after
   the session ends, start again at step 1.

   If no buy is live in that way, use the IDs you checked in step 1.
   - **Still working:** cancel the confirmed order and wait until IBKR shows it ended.
   - **An IBKR execution has no matching accepted fill yet:** keep the adapter running so
     the fill can reach the log. If it does not, **stop: do not clear**. No
     tested procedure or command records that fill. Place nothing and ask the
     developer ([IBKR adapter](../manual/ibkr-adapter.md), "Before any IRA
     clearance below").
3. **With the adapter running, let the ends reach the log, then do step 1
   again.**
   - **Every sell has ended, and buys are open that were not in your first
     list:** the rebalance is no longer stuck. The last sell's end makes the
     engine release the buys, under the same tag. They are live orders: **do not clear or cancel them as stuck.** Leave them to
     finish. (After a retired sell there are no buys.)
   - **Nothing is open:** there is nothing to clear. Stop here; the engine
     would refuse a clearance.
   - **An order from step 1 is still open in the log:** go on only if each open
     order is one the adapter manual's rule lets you clear: never sent, or
     shown by IBKR as cancelled or expired with nothing filled, or with no
     trace there after you settled it with
     `sudo -u ti-trader python3 adapter/ibkr/relay.py resolve ...`
     ([IBKR adapter](../manual/ibkr-adapter.md), "The rule: a clearance may
     name only"). If any open order is not, or you cannot tell, do not clear:
     ask the developer.
4. **Clear the rebalance**, naming the decision and every open order, in any
   order (the tool sorts them). Once an order is cleared, a later IBKR report
   on it is refused and stops the adapter
   ([operator](../manual/operator.md), "A rebalance clearance"). For the
   Traditional IRA, first define [`engine_account`](../manual/operator.md#reading-the-account).

   ```
   sudo -u ti-operator operator rebalance-cleared -inbox /var/lib/trend-investing/engines/trad-ira/operator \
     -account "$(engine_account trad-ira)" \
     -decision <decision ID from the log> \
     -orders <client order id>,<client order id> -by owner -detail "cancelled at IBKR"
   ```

5. **Check it took.** The engine reads the inbox only before its next input
   from the adapter, so wait for one. `journal-query operator <log>` then shows
   the request even if refused. Check `sudo journalctl -u ti-engine@trad-ira`
   for `engine: refused operator record <file>` and the engine's notes folder
   beside the inbox for `<file>.refused`. The note can fail to write. A
   refusal for a different list names the open orders. Do not copy that list into a new clearance: start again at step 1, as
   it may now name live buys. Once it is accepted, the rest of that rebalance
   (its buys, if they were still waiting) is never sent; the next decision
   time decides afresh from IBKR's holdings.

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

If the title instead ends `<n> shares unsold at its end; a later decision's
session cannot be told`, a later decided rebalance of the account is in the
log whose decision session the reporter cannot compare with this sell's, so it
may already have sold the shares and the count is as of the sell's end: check
the actual position in IBKR before any step below. Leave any shares that
remain to a later rebalance, or sell only shares you do not want: the page
states no hand-sale size, since that later rebalance may have decided to keep
or re-buy them. When the sell's own decision session cannot be told, no later
decision ends that card and it goes when the account runs from a fresh run's
log; when only the later decision's session cannot be told, a following
decided rebalance of a later session ends it, and the card is then history
([alerts](../manual/alerts-and-dashboard.md), the
sell-ended row).

If the page's title ends `shares unsold at its end; a later rebalance has
since been decided`, it reached you only after the account's next month-end
was decided from IBKR's holdings. The share count is as of the sell's end, so
check the actual position at IBKR before step 1: there may be nothing left to
decide.

If you followed the still-working page and cancelled the order at IBKR
yourself, this page is that cancellation arriving: carry on below.

If the card says `Start no run from this log, step (4) below included, until
the cause is found`, the engine counted a report from IBKR or the adapter and
then stopped, or a report carries more than one mark. Start no fresh run from
that log (step 5) until the cause is found: follow
[A report counted before the engine failed](../manual/engine.md#a-report-counted-before-the-engine-failed)
or [A report marked more than once](../manual/engine.md#a-report-marked-more-than-once)
first, as the card names.

1. **Decide.** Leaving the shares is safe: the next month-end decides
   afresh from IBKR's holdings and sells them then if the rule no longer
   targets them. To sell them now, go on. Under a title that ends `a later
   rebalance has since been decided`, a later month-end has been decided;
   under one that ends `a later decision's session cannot be told`, one may
   have been. Under either, leave any shares
   that remain to a later rebalance, or, to sell shares you do not want, go
   on (ADR 0026, point 5, amended 2026-10-22: once the rebalance's orders
   are all terminal the next decision decides afresh).
2. **Stop the account's adapter, then its engine**, as the page says
   (`sudo systemctl stop ti-adapter@<instance>`, then
   `sudo systemctl stop ti-engine@<instance>`). A trade by hand while the
   engine runs is an unexplained difference at the next reading
   ([reconciliation](reconciliation.md)).
3. **At IBKR**, confirm no open order exists for the account from any
   client, including cancel-pending orders, and check the actual position.
4. **Check the quantity again.** Use the IRA checks in
   [Selling by hand safely](../manual/states-and-kill-switch.md#selling-by-hand-safely),
   step 5. Check IBKR's executions against the holding now. The page can
   miss a fill. The IRA rule there gives the quantity.
   Under a title that ends `a later decision's session cannot be told` or
   `a later rebalance has since been decided`, the page states no hand-sale
   size and the sell's own rebalance no longer sets one, since a later
   rebalance may have decided to keep or re-buy the shares: sell only shares
   you do not want, counted from the actual position at IBKR, never from the
   number in the title (ADR 0026, point 5, amended 2026-10-22).
   Wait until your order has filled or been cancelled.
5. **Record it with a fresh run**, as "A restart mid-rebalance" below says:
   `operator approve -log <the latest log>` with the post-sale book, then
   start the fresh run with that approval. If the approval states a
   rebalance still in progress (a buy or another sell of it was still
   working when you stopped the engine), record the clearance the tool printed
   with `operator rebalance-cleared` before you start the adapter. Those orders
   must already have ended at IBKR (step 3).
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
4. **To sell now**, with both stopped and no order open, check IBKR's
   executions and the current holding again. The count on the page can
   include shares already sold. Use the IRA checks in
   [Selling by hand safely](../manual/states-and-kill-switch.md#selling-by-hand-safely),
   step 5. The IRA rule there gives the quantity, or says not to sell.
   Neither number on the page is one. Wait until that order has filled
   or been cancelled. Otherwise the next month-end decides afresh.
5. **Start a fresh run** with `operator approve -log <the latest log>`, stating
   the book as it then is, and clearing a Halted incident, or one Degraded on
   this instrument, as above.

If the phone shows `[redacted]`, [find the full key on the server](../manual/alerts-and-dashboard.md#account-numbers-on-the-phone).
Run `operator acknowledge` with that full key to stop the repeats.
Acknowledging the page does not release the count. The page belongs to the
run's own log, so once the reporter reads a fresh run's log it sends no more
repeats, even if that run carries the incident in force. A Pushover page
already ringing continues every 60 seconds until you acknowledge it in the
app or 30 minutes pass. Its GitHub issue stays open unless the reporter saw your
acknowledgement in the old run's log; close it yourself. If a later month-end
holds the sell back again, a new page comes, and it names the state that run is
in.

## A restart mid-rebalance

A crash is resumed from the durable log and carries on where it was (ADR
0027). When you start a fresh Momentum run after a stop, reboot or build
change, the approval carries the unfinished rebalance and the client order
IDs still unresolved in the approved log. Those IDs carry over again at
each fresh start until you clear the rebalance. Meanwhile the engine sends
nothing more for that decision and withholds later months (ADR 0026, point 5).

The fresh run never released those orders, so it refuses any IBKR report on
them, and the adapter stops. So every order must have ended at IBKR **before**
the adapter starts on the fresh run.

**If the engine is running the rebalance it released itself, and you can
choose the moment**, do not stop it yet. Let every order finish, or follow "A stuck rebalance" above, so that
the ends reach this run's log. Then stop the adapter, then the engine. The
approval then states no rebalance in progress and there is nothing to clear.

**If the engine is running a fresh run whose approval carried the rebalance
in**, the orders' ends can never reach this run's log, so do not wait for
them. Stop the adapter only, then do steps 2 and 3 below, reading `fills` in
the log of the run that released the orders. Skip steps 4 and 5: this run is
already approved. Then do steps 6 and 7, naming exactly the orders its
approval stated.

**If the engine is already stopped:**

1. **Keep the adapter and the engine stopped** (adapter first:
   `sudo systemctl stop ti-adapter@<instance>`, then
   `sudo systemctl stop ti-engine@<instance>`).
2. **At IBKR, end every order of the program's.** Match each open order's
   reference to the client order ID in the releasing run's `released` note.
   Cancel each confirmed order still working. Wait until IBKR shows no open
   order, cancel-pending included.
   Then wait for the end of the session
   ([durable log](durable-log.md), "Start a fresh run after an earlier one").
3. **Check each IBKR execution against `journal-query fills` on the run
   that released the orders.** Match the order reference to `client_order_id`
   and the execution ID to `fill_id`. Compare shares for each match. Count
   each execution once and only if `engine` says `accepted`. Check again
   that IBKR shows no open order. If either ID is uncertain, a row says
   `refused` or `not recorded`, or either side has an unmatched trade,
   **do not clear or restart.** Keep the adapter stopped and ask the developer.
   IBKR can send the day's trades again. The fresh run refuses a fill on
   the old order and the adapter stops. Stating the book does not prevent it.
4. **Write the approval** with `operator approve -log <the latest log>`. It
   reads only the log, so it still states the rebalance, its phase and every
   order whose end the log does not hold, although they have now ended at
   IBKR. It prints them and the clearance to record
   ([operator](../manual/operator.md), "An approval"). The engine refuses an
   approval that states none, or another rebalance. If the tool says
   `no approval is written without a stated book`, do what it says, then add
   the book as you read it in IBKR now, after step 2
   ([operator](../manual/operator.md), "A refused report on a sale").
5. **Start the fresh run's engine** with that approval. Leave the adapter
   stopped.
6. **Record the clearance the tool printed** (`operator rebalance-cleared
   -decision <decision> -orders <id,...>`, with the inbox and account as in
   "A stuck rebalance"), naming exactly the orders the approval stated, none
   left out. The engine refuses any other list. If the approval stated no
   rebalance, skip this step.
7. **Start the adapter.** The engine reads the clearance before the adapter's
   first input. Check the log, engine output and notes as in step 5 of
   "A stuck rebalance". Until it is accepted, every month is withheld as
   `rebalance-in-progress`; after it, the next decision time decides afresh
   from IBKR's holdings.

If the adapter stops with `EngineRejected` naming one of those orders, do not
restart it: follow [operator](../manual/operator.md), "A report on a cleared
order".

## Rehearsing a month

For the [IRA dry-run gate](../live-trading/plan.md#9-phases), replay a
recorded month **on the server through the installed engine** (owner
decision, 2026-10-28). Require both a [shadow replay](../manual/shadow-replay.md#rehearsing-an-ira-month)
PASS on a private copy and a successful `ira-month-check` on the same
bytes. A shadow PASS alone can reproduce a bad month perfectly. Richard
still signs both halves in the [checklist](ira-drill-checklist.md).
This cannot repair a missed month, establish fractional adapter readiness
(M6b) or authorize orders. The Traditional IRA is already on paper. Never
switch it back or relabel a paper log to run this check.

### Freeze the evidence

In Bash on the Mac mini, use a clean checkout of the installed release.
Substitute the SSH host, the selected durable log's basename and the
actual NYSE close in UTC (including early closes). For the Roth, use
`ira=roth-ira`. Use a fresh
private `~/shadow` outside the repository and iCloud. Archive any previous
attempt intact before starting. Stop on **any** error and keep even partial
copies and failed reports.

```bash
set -euo pipefail
umask 077
server=SERVER
ira=trad-ira
month=recorded.log
close=2025-01-31T21:00:00Z
case "$ira" in trad-ira|roth-ira) ;; *) exit 1 ;; esac
case "$month" in */*) exit 1 ;; *.log) ;; *) exit 1 ;; esac
mkdir ~/shadow
ssh "$server" 'sudo ti-release --status' | tee ~/shadow/install.txt
stamp=$(scripts/build-stamp.sh --require-clean)
grep -Fx "engine: $stamp" ~/shadow/install.txt
grep -Fx "  ti-engine: $stamp" ~/shadow/install.txt
```

Require a known engine tag and no unfinished install or warning. The
`ti-engine` line checks the installed bytes against release records
(`deploy/release.sh`, `tag_of`). The `engine` line reads the installed
`BUILD`. Other programs can be newer. Leave services, timers, inboxes,
notes and `run.env` alone. Copy all durable logs, preserving names and
modification times for predecessor order. A data stream or end-of-run
journal alone lacks the required inputs.

```bash
for instance in boost "$ira"; do
  mkdir ~/shadow/"$instance"
  ssh "$server" "sudo -u ti-trader sh -c 'cd /var/lib/trend-investing/engines/$instance && tar --format=pax -cf - *.log'" |
    tar -C ~/shadow/"$instance" -xf -
done
ssh "$server" "sudo -u ti-trader cat /etc/trend-investing/engines/$ira.config" > ~/shadow/"$ira.config"
log=~/shadow/"$ira/$month"
test -f "$log"
shasum -a 256 ~/shadow/"$ira.config" ~/shadow/{boost,"$ira"}/*.log > ~/shadow/SHA256SUMS
```

Check the copy covers the latest close as in the manual. If copying an
active log raced a write, take another complete copy in a fresh attempt.
Keep the whole history even if the manual's former-account exception
requires a separate replay folder.

### Replay and check the selected run

Optionally run the [pre-install comparison](../manual/shadow-replay.md#running-it)
on the Mac mini first, without `-expected`. Its report can flag problems
early. Only the server replay counts toward this gate.

**Run the installed engine on the server.** Continue in the same Mac mini
Bash session. The SSH commands put the frozen log in a new private folder
under the SSH user's home, verify its checksum and run the installed binary
there as that user. Never pass the live log or engine directory to replay.
Keep the copy separate from service state and retain its location privately.

```bash
remote=$(ssh "$server" 'umask 077; mktemp -d ira-month.XXXXXXXX')
[[ $remote =~ ^ira-month[.][a-zA-Z0-9]{8}$ ]] || exit 1
printf '%s\n' "$remote" > ~/shadow/server-folder.txt
ssh "$server" "umask 077; cat > '$remote/month.log'" < "$log"
digest=$(shasum -a 256 < "$log")
verify_copy() {
  printf '%s  month.log\n' "${digest%% *}" | ssh "$server" "cd '$remote' && sha256sum -c -"
}
verify_copy
```

Run the installed binary below. If you know the installed tag predates
the subcommand, keep the failed invocation's output in `month.txt` and
follow the same-tag instructions below. This exception applies only to
an unavailable subcommand. A failed comparison always stops the gate.

```bash
ssh "$server" "cd '$remote' && /opt/trend-investing/bin/ti-engine shadow-replay month.log" 2>&1 | tee ~/shadow/month.txt
tail -n 1 ~/shadow/month.txt | grep '^PASS: '
awk '/the candidate refused/ {exit 1}' ~/shadow/month.txt
verify_copy
```

Require exit zero and **PASS** without `-expected`. Check the selected log
in the main section, above any older-rules section. Require a complete
comparison from the recorded start time and identical full `recorded by`
and `re-decided by` versions. An abandoned start, older-rules report, stop,
skipped input or difference cannot qualify. Replay this log alone so the
refusal count applies to it. Require **no** `the candidate refused` line.
Even a matching replay can have refused an input. The durable log lacks
the original wire reply, so an empty decision group cannot prove what
happened (`internal/journal/recorder.go`, ADR 0027).

**If the installed build predates `shadow-replay`**, keep its diagnostic.
Also run that exact tag's own Linux x86_64 `ti-engine` release asset on
the server against the same verified copy. Verify its checksum and build
attestation as for [an installed release](../manual/server.md#upgrading-the-programs).
Place the verified executable in the private server folder, leaving the
installation untouched. If Bash exited, restore the same settings and
variables, read `remote` from `~/shadow/server-folder.txt` and redefine
`verify_copy` above. Keep the original copies and reports.

```bash
verify_copy
ssh "$server" "cd '$remote' && sha256sum ti-engine && ./ti-engine shadow-replay month.log" 2>&1 | tee ~/shadow/release-month.txt
tail -n 1 ~/shadow/release-month.txt | grep '^PASS: '
awk '/the candidate refused/ {exit 1}' ~/shadow/release-month.txt
verify_copy
```

Apply the same version and comparison checks. Record the missing
subcommand, tag, binary checksum, which binary ran and both outcomes.
If the same-tag asset also lacks the subcommand or cannot produce the
required PASS, leave the gate pending. Never substitute a different tag
or a Mac build.

**Check the recorded month on the Mac mini.** The server has no Go.
Use the private copies, including predecessor logs. Verify the installed
engine still matches the recorded tag.

```bash
ssh "$server" 'sudo ti-release --status' | tee ~/shadow/install-after.txt
grep -Fx "engine: $stamp" ~/shadow/install-after.txt
grep -Fx "  ti-engine: $stamp" ~/shadow/install-after.txt
go run ./scripts/ira-month-check ~/shadow/"$ira.config" "$stamp" "$log" "$close" 2>&1 | tee ~/shadow/check.txt
shasum -a 256 -c ~/shadow/SHA256SUMS
```

Require `<close> recorded month checks passed` and successful exits.
That includes **no withheld picks** and explicit **`send=false` on every
release**. The helper reads committed records only. It uses the engine's
configuration loader and restart checks because a file checksum cannot
reproduce load-time defaults or establish the state an approval must carry.

| Evidence required | Where it is checked |
| --- | --- |
| No broker, adapter, serving engine or live socket involved | [Shadow replay](../manual/shadow-replay.md#what-it-does-and-why-it-exists) reads copies in process. There is no listener to wait for, live unit or stale socket to guard, child to shut down, or production restart. Both commands must finish cleanly. |
| Intact records, payload hashes, commits and chain | `cmd/engine/shadow.go` (`readShadowLog`) and the helper use `journal.RecoverLog`. Save any torn tail but count nothing after the last commit. A damaged log fails. |
| One opening configuration, same IRA, Momentum dry-run, same strategy, rules, build and configuration | The install checks above and `ira-month-check` compare the installed configuration after defaults, its ADR 0016 hash, full version and every input's account where present. `shadowLog` recomposes the recorded configuration without defaults at its original event time (the former `-as-of`) and checks the hash and envelope. |
| Unchanged approval as the second input, required after an earlier run | `shadowLog` arms the handler and replays the original approval. The helper checks every selected log's history. It sets aside the selected run's crashed sources and abandoned copies, and rejects other repeated starts. If an earlier run remains, the approval must name the latest one and its final committed hash. The helper validates the account and Momentum shape and checks the rebalance, incident, sale attempt and pending cash against the last state even across configuration-only starts (ADR 0027). |
| All committed inputs in delivery order, including warm-up, universe, marks, broker and account snapshots, Flex and owner instructions | `internal/shadow/shadow.go` (`Replay`) checks canonical input bytes and rejects duplicate input IDs. No sender rewrite or time filter. An after-close reading may precede its close-stamped snapshot. This does not test socket admission. |
| Exactly one clean decision for the requested month-end | The helper requires the exact close and the earliest following calendar session in a later New York month, one matching `strategy.targets.decided`, outcome `decided` and no withheld picks. |
| No sendable order anywhere, no refusal for this rebalance | The helper requires explicit `send=false` on **every** release in the log and rejects `risk.order.refused` under the selected decision's tag in either phase. Other months' order refusals are separate. |
| Order identities and comparisons | The helper checks nonempty client IDs, unique plan and outcome IDs, matching prefixes, earlier plan links and resolved order references in causation and correlation IDs. `compareGroup` and `FirstDifference` compare exact IDs, counts, order and fields of all decisions, including targets, plans, releases and refusals. Only sequence and strategy version are aligned for comparison. The full version is checked separately. |
| Private evidence, including failures | Keep the unchanged copies, configuration, checksums, install status and reports together. Shadow replay masks broker IDs and writes no new journal. Keep raw evidence private and record only a dated result and private reference in the checklist (lessons L11 and L12). |

For a shadow replay failure, read the first difference in the report.
For an `ira-month-check` failure, read `check.txt`. Predecessor log numbers
count all earlier `.log` files from 1 by modification time, oldest first,
with ties in filename order. The damage report gives the physical line
number in that file, counting the header as line 1 and including commit lines.
To inspect line N privately, replace N in `sed -n 'Np'` and run it on the
private copy of that file. For order refusals,
inspect `go run ./cmd/journal-query refusals "$log"` privately. Record a
failed attempt and leave the gate pending. Never edit a log or waive a
difference to obtain a pass.

## Restart and missed-rebalance drill with a fake venue

A normal dry-run completes its sells and buys at the same close using
synthetic cancellations (ADR 0026 point 2); stopping it cannot leave sells
working. Use the isolated fake below to exercise the real paper-mode engine
and operator CLI **without an adapter or broker connection**. Do this before
any IRA paper order. For this separate server drill, stop the production
IRA adapter and data timer first, then its engine. Leave logs, inbox, notes and `run.env` intact.

```bash
ira=trad-ira
sudo systemctl stop "ti-adapter@$ira.service" "ti-data@$ira.timer"
sudo systemctl stop "ti-engine@$ira.service"
```

Do not change their mode or start a paper adapter. The owner recorded the
real Traditional IRA as a **Cash** account in the [drill checklist](ira-drill-checklist-trad-ira.md)
on 2026-11-29. The shipped planner uses `total-cash` for buys, including
unsettled sale proceeds (`deploy/etc/engines/trad-ira.config`,
`internal/targetweight/momentum_run.go`, ADR 0026, point 2, "Budget").
In a cash account, buying with unsettled sale proceeds and selling before
they settle can be a free-riding violation (IBKR's cash-account
documentation, cited in ADR 0026, amendment of 2026-12-25). Before live the
account is either switched to IRA Margin, the owner's pending step under plan
decision D5 ([plan](../live-trading/plan.md), D5), or run on the
`cash-account` budget source once its remaining slices land
([momentum](../manual/momentum.md), step 8).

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

`ira-stream.py --month-fixture` publishes a
complete synthetic stream atomically; its default mode remains the
non-decision warm-up. Preserve the evidence, record dated PASS/FAIL rows, restore the
production instance by [fresh approval](durable-log.md#restarting-an-engine)
(never reuse the old `run.env`), start its data timer and adapter, and perform
the same-day probe.
Gateway restart, logged-out pages, withheld-rebalance pages and real
month-end observations remain Richard's server checks (lessons L4/L10/L11).
