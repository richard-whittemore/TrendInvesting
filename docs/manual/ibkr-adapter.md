# The IBKR adapter: between the engine and IBKR

*For the owner. What the adapter is, what it does between an engine and
IBKR, what of it runs today and what does not, every stop it can make and
the command that settles each, and what can go wrong. The sending rules in
detail are in [paper trading](paper-trading.md) and
[re-delivery](redelivery.md); this chapter is the map.*

## What it is and why

The engines never talk to IBKR. Each engine has one **adapter**, a Python
program in `adapter/ibkr/` that sits between IB Gateway (IBKR's own
login-and-connection program, kept logged in on the server by IBC) and the
engine's private socket (ADR 0025; ADR 0014 for the socket). It has no
strategy logic. It turns IBKR's account figures and reports into the
engine's inputs, and the engine's released orders into IBKR orders.

It is separate from the engine because IBKR's own client library is Python
(`ibapi`), and because a fault on the IBKR side should stop one account's
link, not the program that holds the record (ADR 0025, plan section 3).

Before connecting, the start command checks that `America/New_York` is
installed. It uses that zone for IBKR's execution and connection times
under every New York name or Eastern label (ADR 0019, note of 2026-10-28).
If it is missing, run `sudo deploy/provision.sh base` to install `tzdata`,
then start the adapter again. The legacy `US/Eastern` zone and
`tzdata-legacy` package are not required.

## Fractional quantities on the Traditional IRA

The IRA uses D7-F (ADR 0026): set the engine's `execution.share_quantity`
to `fractional` and `execution.fractional_increment` to `"1"` (one whole
share: IBKR refuses fractional stock orders over the API with error 10243;
ADR 0026, amendment of 2026-11-29), and
its adapter's `account_snapshot_version` to **6**. Enable fractional trading
on that IRA in IBKR if you use an increment below one share (the
Traditional IRA's increment of one share sends whole shares; nothing in the
repository shows what IBKR's account settings require at that increment) and
keep dividend reinvestment **off**: a reinvestment buys shares outside the
engine's orders, which the next reading shows as a difference
([reconciliation](reconciliation.md)). The repository does not say where
IBKR's setting is. Existing installed
adapter files are never overwritten by provisioning: update that setting
explicitly and run the same-day probe with `--snapshot-version 6` and the
expected mode (`--mode paper` for the Traditional IRA today).

IBKR positions and executions are read as exact decimals, to at most four
places. At an increment below one share (which IBKR refuses over the API
today; the IRA ships a one-share increment), an order for 7.25 shares would
be handed to IBKR as decimal 7.25, and a fill of 3.5 would leave 3.75
outstanding. At the IRA's increment every order and fill is whole shares. The summary, dashboard and probe use the
same account policy. Trailing zeros do not count (`3.50000` is 3.5 shares).
The adapter refuses any nonzero digit beyond four places and any fraction
on a whole-share account. When converting shares to engine units, it checks
the digits and exponent first, so even `1E+999999999` is refused as an
overflow without writing out the zeros. If IBKR shows an already reported
order again, the adapter compares the decimal shares directly and stops if
the quantity changed. It never rounds a quantity to fit.

The engine records integer ten-thousandths with `quantity_scale: 10000`:
12.3456 shares is quantity 123456. Fractional account snapshots use v6 (v7
when IBKR's finished answer holds no `SettledCash`, which is then left out),
broker snapshots v3, reconciliations v2, fills v6 and lifecycle reports v4
(v5 for synthetic dry-run cancels). Legacy whole-share versions remain
readable; v4 account snapshots still mean whole shares. Boost keeps its
whole-share configuration. Dry-run sends nothing; paper sending remains
subject to the paper gate, and live sending is not built: the engine
refuses `-mode live` until the limited-live gate (`cmd/engine/compose.go`).

## What it does, piece by piece

| Piece (file) | What it does | Built? |
| --- | --- | --- |
| Configuration (`config.py`) | Host, port (4002 is IB Gateway's paper port), this engine's client ID, the IBKR account, the mode, the timing bounds (`commission_wait` among them) and `con_ids`, IBKR's contract number for each instrument. Every value is required except the nightly retry-wait settings ("Nightly Gateway restart", below), `gateway_clock_check_interval` (43200 seconds, 12 hours, when left out; allowed range 1 to 48 hours), `paper_sending_enabled` (off when left out), and the IRA's two, `account_snapshot_version` (3, Boost's, when left out; 6 for an IRA, which runs D7-F, whole-share or fractional; the adapter still accepts 4, the retired D7-L's, and writes it if a configuration sets it, so an IRA adapter configuration kept from before D7-F (provisioning keeps existing configurations) must be changed to 6 together with its engine configuration) and `resolve_contracts` (off when left out; on for an IRA). Every configuration without the nightly keys, including the IRAs', now uses the default nightly window and waits through it after connection or incomplete-read failures ("Nightly Gateway restart", below; "The IRAs' adapter", below). The required timing values include `mark_timeout`, how long the adapter waits for IBKR's last prices (the example sets 15 seconds: IBKR sends the last price at once but only finishes the request at the end of an 11-second window, and the adapter takes a price only from a finished request, so a wait of 11 seconds or less can miss a price IBKR did send). A key that looks like a credential is refused: the adapter never holds the IBKR login, IBC does. A paper configuration must name a paper account (beginning `DU`), and a `live` one must not. The file check itself accepts `live` with a non-paper account, but the adapter then stops at start, before it contacts the engine or IBKR ("Every stop, and the command that settles it", below) | Built |
| Connection (`connection.py`) | Connects under the engine's own **client ID** (Boost 11, Traditional IRA 12, Roth IRA 13; 0 is refused). Set IB Gateway's **Master API client ID** to it (Configure > Settings > API > Settings): IBKR shows an API client other clients' and TWS's executions only then, and the adapter asks for every client's (`docs/runbooks/first-paper-order.md`, A4); its check of the holdings and cash since the previous close needs no client ID ([paper trading](paper-trading.md), "A paper day"). It notices a lost link (a closed socket, IBKR's codes 1100, 2110, 504, 1300, or no answer to a heartbeat) and a restored one (1101, 1102), after which it matches IBKR's orders and balances again before sending, and reconnects with growing pauses. When Gateway says it has lost IBKR's servers (1100 or 2110) it waits for Gateway to restore them (1101, 1102) until the later of the scheduled window end and loss time plus `restore_timeout` (outside a window, `restore_timeout`; "Scheduled interruptions" below), and only while Gateway's connection stays open: if the connection closes during that wait, it reports the link lost at once and connects again straight away. Each new session records which accounts the IBKR login manages | Built |
| Account read (`account.py`, `snapshot.py`) | Reads positions, net liquidation, total cash, Excess Liquidity and every open order in one pass, then asks IBKR's clock once, after every component is collected, for the reading's time (the adapter's own receipt time is only the starting fallback: if the link failed before IBKR could answer, the reading keeps that local time and every component is marked **unreadable**), and builds the records the engine reads from one reading: the engine's **account snapshot** (positions and net liquidation, which orders are valued against), the **broker snapshot** the risk gate sizes sells from and the margin alarm watches, both stamped as of the session's close when the reading stands for it (your decision of 2026-10-18) or at the read time with the reason, the **mark** (the delivered bar's official close, IBKR's last price beside it, which the price band compares with when it is set), and the **reconciliation** the engine compares against its book. For an IRA (`account_snapshot_version` 6, D7-F; version 4, the retired D7-L's, is still written by a configuration that sets it, and is found in recorded D7-L logs) the account snapshot includes the same positions and net liquidation with IBKR's **settled cash** (`SettledCash`) and **total cash** (`TotalCashValue`) beside them, from the same reading; versions 4 and 6 require both figures. The paper Traditional IRA receives no `SettledCash` from IBKR, either in account updates or a one-shot summary. With the adapter configured for version 6, an ended download without that row instead writes **version 7**, with settled cash **unavailable**, never zero. No server setting changes. Invalid settled-cash rows and every other missing balance still stop the read. Under the account's `total-cash` rule, settled cash funds neither buys nor the unexplained-cash-drop check (ADR 0026, Budget; owner decision 2026-11-14). A switch to `settled-cash` needs a settled-cash source first: the engine halts on version 7 under that rule (ADR 0019). `SettledCashByDate` is not read. Every other required component IBKR did not deliver, or delivered in a form the engine cannot hold exactly, is marked **unreadable**, never sent as zero ([reconciliation](reconciliation.md), "What the adapter sends") | Built |
| Contracts (`snapshot.py`, `resolve_contracts`) | For an IRA only (`resolve_contracts`): asks IBKR, by name (a class share in IBKR's spelling, `BRK.B` as `BRK B`), for the contract of each instrument a delivery marks, as a US-dollar stock on SMART, and records the one contract IBKR answers (its contract number, SMART, its primary exchange, US dollars) with the mark. A name IBKR answers with no contract, more than one, or one that is not that name's own US-dollar stock gets no mark ("Contracts and marks for an IRA", below) | Built, against a stand-in for IB Gateway built from what IBKR's own `ibapi` hands the adapter |
| Same-day probe (`probe.py`) | `python3 -m adapter.ibkr probe --mode paper ...` reads one start's journal lines and the engine's durable log, talks to nothing, and says check by check whether the start worked ("The same-day probe", below) | Built; run on the server after every adapter install |
| Relay (`relay.py`) | Keeps the input waiting for the engine's reply in a small file on disk (the **pending file**), asks the engine for that reply again after either side restarts, and hands each released order marked `send` to the sender once, writing "about to send" before and "sent" after (the **hand-over** marks) ([re-delivery](redelivery.md)) | Built |
| Saved margin readings (`outbox_guard.py`) | Checks margin readings, broker snapshots and account snapshots at startup, before cleanup each turn and before each part read from the staged file enters the outbox ("The margin ratio" below) | Built and tested with a stand-in engine |
| Sender (`sender.py`) | Sends a released order to IB Gateway only in paper, on a paper account the login manages, while the link is up and matched, as a DAY limit order in the account's configured share units released in today's New York session, under IBKR's next order number (never reused). Dry-run never sends. Live is refused | Built and tested against a stand-in for IB Gateway. It has also placed orders on IBKR's real paper servers that filled: Boost's first paper order on 2026-11-24 and the Traditional IRA's first month-end rebalance on 2026-12-01 ([paper trading](paper-trading.md)). Live sending stays refused |
| Reports (`orders.py`, `reports.py`) | Turns IBKR's answers on this engine's orders into the engine's inputs: a status change (working, cancelling, cancelled, refused) and each fill with IBKR's commission and time. An order IBKR rejects under its order number with code 201 ("Order rejected") or 10243 ("Fractional-sized order cannot be placed via API"; ADR 0026, amendment of 2026-11-29) is recorded as refused (`invalid`) with IBKR's reason, whether or not IBKR showed it working first; an Inactive or Cancelled status of that order after IBKR's error is that same refusal, recorded once. A status before the error is held and read as that refusal only for an order IBKR has not shown (no openOrder yet). After IBKR has shown the order, an Inactive or Cancelled status that comes before the error stops the adapter, fail closed, with no refusal recorded, and you reconcile the order. Not yet observed against IBKR for 10243: the 2026-11-29 check was a what-if order, never placed, so the callback order IBKR uses for a placed fractional order is unconfirmed; the adapter accepts the status and the refusal in either order only for an order IBKR has not shown. A fill is recorded only once its commission arrives, at the price IBKR gives for that trade. IBKR can mark a price as not set: on an order's status that price is read as absent and nothing stops (an order with no fill has none), but a trade with no price stops the adapter (`UnreportableOrder`, "has price None") with no fill recorded, and you check the trade in IBKR. One login can serve several accounts: an order or trade IBKR names as another account's is skipped before its numbers and times are read, so a price there that is missing, infinite or not a number never stops this account's adapter, at a start, a reconnect or between them; the same on this account's own trade stops it. An open order or a trade that names no account at all stops the adapter (`AccountNotNamed`), whatever its numbers: nobody can tell whose it is, and skipping it could hide this account's own order, which would then be placed a second time (ADR 0025 point 5). One check does this wherever the adapter reads one: at a start or reconnect, with an order due, in every reading of the account (after the close, and during the session), and the moment one arrives in between. IBKR marks the end of its open-order list without saying which request it answers, so the adapter asks for one list at a time: a read waits for an earlier list to end (and drops the link if it never does) before it asks, so an earlier list's late orders are never read as a later one's. As a session starts, IB Gateway sends a list and an end-of-list mark nobody asked for; the adapter takes them before it asks for anything, waiting for that mark for at most 2 seconds after the last order Gateway sends unasked, and 10 seconds in all. If the connection closes, or IBKR sends an error that ends a connection (one under no order: IBKR's message about an order, under its order number, is kept and read as usual), during that wait, the connection attempt has failed and is tried again with the usual backoff; it is never reported connected. What is guaranteed at a start or reconnect: the open orders are taken as IBKR's whole list only when two reads in a row show the same orders in the same states, and the account read taken after them shows the same working orders; when it does not (an order filled, was cancelled or was placed while the adapter read), the orders and then the account are read again, up to four account reads. After each read the adapter waits until no open-order message has come for 2 seconds, and a read during or after which an order or an end-of-list mark arrived that no list was waiting for counts as no read, so two reads cut short the same way never pass. If the messages never pause for 2 seconds within 10 seconds, the link is dropped, made again and matched again, as after any drop; a link dropped during three reconciles in a row, with none completed between them, stops the adapter (`ReconcileIncomplete`). An execution in the account that arrives during these reads, and is not among the executions just read, has the orders and the account read again too; an order the engine released that fills meanwhile is then among them, and the start goes on. After three disagreements in a row, or four account reads that never agree with the orders, the adapter stops (`ReconcileIncomplete`) and nothing is sent. Outside a start or reconnect, the adapter also waits for that quiet before its next read whenever an order or an end-of-list mark arrived that no list was waiting for (IBKR's echo of an order the adapter itself just placed, matched to it by its order number, is expected and never makes a read wait), or a connection began without Gateway's unasked mark, so a link left one list behind is brought level before it is read again; a list that simply ends with no order (every list, while no order is open at IBKR) costs the next read no wait. What the first live IB Gateway must still confirm: that it sends its unasked mark before the adapter's first request, as the stand-in gateway does; an unasked mark that came later would cut one read short, which the quiet wait after it then catches | Built |
| Real IBKR client (`real_client.py`) | The only part that imports `ibapi` | Built; it places an order only in paper, on a paper account the login manages, with `paper_sending_enabled` switched on, and the hand-run paper-account test against IBKR (`docs/runbooks/first-paper-order.md`) is the check of the installed `ibapi` and pinned Gateway together; its first order, Boost's, filled on 2026-11-24. A specific case not yet seen at IBKR stays listed where it is described (for example code 10243, under Reports); no live order goes out before the limited-live gate |
| Main loop (`loop.py`) | At start: takes the pending file's lock, connects to the engine's socket, reads the engine's durable log, connects to IB Gateway, matches IBKR's orders against the orders the engine released, records IBKR's positions and cash for the engine to reconcile once the engine holds a book (read only once every replayed fill is recorded, sent before any market data, and, with an order due, tried at most three times in a row if IBKR does not give the positions or cash or cuts the reading off, then it stops for you), then asks again for any input a stop left waiting. It does the same after every reconnect. Each step reads IB Gateway's callbacks and, while the link is up and matched, sends the engine its waiting inputs in order ([re-delivery](redelivery.md)). Before each input it reads the engine's durable log for the input numbers and the run, but parses only what the engine added since the last input: the earlier part is checked byte for byte (by its SHA-256) against what it already read, and if the file was replaced, got shorter or changed there, it reads the whole log again, exactly as at start, and refuses whatever the whole read refuses. So a long batch (an IRA warm-up of thousands of inputs) costs about the same per input at the end as at the start, and memory holds the inputs' IDs, not the log. It checks whether a reading after the close can stand for the close: read after it, on the close's own date, or on a later date before the next open with the Flex reader's executions proof showing nothing executed from the close to the midnight IBKR's own list starts at and no fill journalled since the close (your decision of 2026-10-27; until 9:00 New York a delivery waits for that proof rather than withhold; [reconciliation](reconciliation.md), "The executions proof"); no open order at IBKR, from any client; no execution at or since the close; every holding with an official close in the file and IBKR's own net liquidation positive; and the holdings and cash those of the previous close adjusted by the fills since (cash within 1% of net liquidation). The previous close is the last account snapshot of this run or of the earlier runs its approvals name, or the starting book you stated when approving the account's first run, so a fresh run's first reading is compared too; one that differs is never taken as the book ([paper trading](paper-trading.md), "A paper day"). When it stops it closes its connection to the engine, which takes one at a time | Built, against the stand-in gateway, a stand-in engine and, in the rehearsal, the real engine |
| Previous close's book (`book_basis.py`) | Finds the [daily and cumulative bases](#the-book-basis) through the chain of Run approvals. An unreadable log, a broken hash chain, a selected book without readable cash, or one IBKR execution twice in the fills it counts since the previous close (queued fills included; [reconciliation](reconciliation.md), "What can go wrong") stops the adapter, before any kept bases file is written. A starting book in another currency is never compared. | Built, against a stand-in for IB Gateway and the engine |
| Margin reading (`margin_reading.py`) | For the joint account only: every 5 minutes while the market is open, reads Excess Liquidity and net liquidation and sends them to the engine for the margin alarm ("The margin reading during the day", below) | Built, against a stand-in Gateway and the real engine; not yet run against IBKR |
| Extra full snapshot (`urgent_snapshot.py`) | For the joint account: when the engine holds an urgent margin-alarm sale because the last full snapshot is too old, takes one full snapshot at once, once for each alarm ("The extra full snapshot for an urgent sale", below) | Built, against a stand-in Gateway and the real engine; its adapter part is on the server since 2026-12-16, and it waits for the next engine, on rules 1.40.0 or later, to be installed there |
| Market-data delivery (`delivery.py`) | Picks up each file the data job writes for the run (`--streams`), oldest first, and hands it to the engine through the outbox behind one fresh account reading: the account snapshot, the broker snapshot, a run's first reconciliation, then the file's lines with SPY's mark (the bar's official close) just before the last session's close; each input once, with the engine's own input numbers; refuses a file not as the data job writes it, not this run's, or older than one delivered ([market data](market-data.md), "What happens to the file"). An IRA's data job makes the same checks of a new file, with the same code, before it lists it, so the adapter should not meet a listed file it refuses ([market data](market-data.md), "A file the adapter would refuse"). **No decision after a close needs IBKR market-data permissions**: nothing in it is sized from IBKR's last price; the price band compares with it when it is set. The urgent sale during the session does need that price ("The extra full snapshot for an urgent sale", below). Every file carries a reconciliation of the same reading, ahead of its snapshots once the engine holds a book; in a run's first file it goes behind them when the reading matched the previous close or your starting book; when it did not it goes alone, the snapshots withheld, so the engine, holding no book, halts rather than take the difference as the book | Built, against a stand-in for IB Gateway and the engine, and rehearsed with the real engine |
| Engine link (`engine_client.py`) | The adapter's side of the engine's socket: one input at a time, and a reply is used only if it is the answer to that input from the run now running, and only if its payload checksum covers the exact bytes of the payload the adapter reads: a reply that states any name twice, whose checksum fits other bytes in the line, or that holds NaN, an infinity or a number, integer or not, too large for a floating-point number, is treated as a lost engine (the connection is dropped, nothing is handed over, and the input stays awaiting its reply). Such a refusal does not clear by itself: the engine answers the same input with the same committed reply every time it is asked, so the adapter stops with "EngineUnavailable"; follow that stop's row in [Every stop, and the command that settles it](#every-stop-and-the-command-that-settles-it) (a refusal is a fault: investigate). An input above the 1 MiB frame limit is never sent: the adapter stops at once | Built, against a stand-in engine |
| `ibapi` pin (`ibapi_pin.py`) | Refuses to start unless the `ibapi` installed (`provision.sh twsapi`) is the version pinned with the adapter's code | Built |
| Start command (`cli.py`) | `python3 -m adapter.ibkr run ...`, what `ti-adapter-boost.service` runs, and for an IRA `ti-adapter@<instance>.service` (`--client-id` refuses a configuration naming another client ID than the instance's settings); reads the account number from the adapter's own account file and never logs it ([paper trading](paper-trading.md), "Starting the adapter") | Built; runs on the server for Boost and the Traditional IRA |

### "Reconciled": what the adapter means by it

On every connect and reconnect the adapter must match IBKR's open orders,
trades and balances with its own records before it sends anything (ADR
0025, point 5). The code and the runbooks call this "reconciled". It is
**not** the engine's reconciliation, which compares IBKR's positions and
cash with the engine's book and can put the account in Degraded or Halted
([reconciliation](reconciliation.md)); the adapter sends the record for
that one from the same read, at a run's first delivery and at every later
start and reconnect. The
[glossary](glossary.md) lists all three meanings.

### The book basis

Before staging a new batch or staging a `queuing` batch again, the adapter
checks the post-close reading against two books (ADR 0019 and ADR 0027).
It walks the current log and the runs linked by approval, newest first.

- **Daily** measures `cash_drift` from the latest account snapshot, using
  holdings from the snapshot and cash from the reconciliation of the same
  reading. Their input IDs end in `:account.snapshot` and
  `:account.reconciliation` with the same prefix.
- **Cumulative** measures `unexplained_cash` from the latest reconciliation
  the engine matched or explained with `cash_compared` true. If a later
  result explains a pending reading by ID, the original reading sets the
  cutoff. If the chain has no cumulative basis at all, the adapter copies
  the daily basis, so the cumulative figure shows just that day's drift.
  The [first cash check](reconciliation.md#the-joint-accounts-cash) still
  needs a verified amount.

An approval stating a book supplies both bases as of approval, unless a
newer reading supersedes one. An approval stating no book leaves the
chain intact. For each basis, fills count from its cutoff up to, but
excluding, the new reading. Each basis needs readable `total_cash` in USD,
the account's currency. Zero counts, even when the snapshot itself carries
only holdings. A reconciliation whose `total_cash` was read must state
`currency` as `USD`; one that lists it unreadable states none. Every
reconciliation states `unreadable` as a sorted list of distinct component names (`positions`,
`total-cash`), empty when both were read. A starting book needs no such
list. A missing or malformed list on a reconciliation, or ambiguous
capitalization of `total_cash`, `currency` or `unreadable`, stops selection.
Selection also stops if a snapshot has no matching reconciliation or the
selected amount is missing, null, listed as unreadable or not a stated
JSON number. The adapter refuses a bool, text (even numeric text), IBKR's
unset marker of either sign and a figure that cannot be sent exactly, such
as a subnormal. The adapter cannot use an older approval,
the other basis or a live balance to fill the gap. A restart checks again
at the next selection.

**At startup** the adapter makes the same walk under its lock after
connecting to the engine and checking limits, saved inputs and
[interrupted report settlements](redelivery.md#an-interrupted-report-settlement),
before it retries a pending input, resumes a queued batch or sends anything. It
reads the linked logs the walk needs, back to both bases and to each named
order's release; an older log is not read. It stops for a person on any
fault above, and also on a log it needs that is missing, unreadable or
changed, a broken record chain, a log whose Run approval is not its
second record, straight after its configuration, or that holds more than
one, a refusal or failure mark on a
reconciliation or broker snapshot, an invalid mark, or a report marked
more than once in any log it reads, an outbox fill, a fill committed in
this run's log, or a fill the walk reaches in an earlier run's log
(including the history it reads to complete an order), at a version this
build never wrote or that is not a fill as the adapter records one, or
that names another account than the one the adapter is configured for,
or a fill committed in this run's log or queued that names the same
execution as another such fill under a different input ID, or a basis that
cannot be
compared with (such as a starting book in another currency). A single valid
refusal or failure mark on a fill or another report does not stop it. The
adapter exits 1 and the unit's failure page fires. It runs this check even
with no streams folder. Every new or retried reading checks the outbox's
fills the same way, and stops on the same faults.

**A fill awaiting a reply.** After the outbox passes, the adapter checks
the fill in the pending file itself, even if the outbox holds a copy.
With or without streams, it first reads the saved fill for repeated field
names, including those in the payload. It then checks the version against
the quantity scale, the fill's fields and its account, just as for a queued fill.
It requires a commission even when zero, and a fill time in whole seconds
with a time zone, after 0001-01-01T00:00:00Z (the engine refuses that
zero time). It refuses a price at IBKR's "no price" marker (the largest
number the gateway can send, read as unset from 1.7e308 up, as for a fill
IBKR reports); a price saved as a whole number is read as the engine reads it,
so one at that marker, or too large to read, is refused too. It also checks that the execution ID has a base and a
final segment separated by a dot so the journal can recognise corrections.
A queued fill in the outbox is held to the same time, price and
execution-ID rules.

If any check fails, the adapter stops before resuming delivery, seeding
the order journal or replaying the input. The message names the pending
file (or the outbox, for a queued fill) and quotes the input ID with
account numbers masked and line breaks escaped. The same protection applies to an order ID in a version refusal,
for a queued fill as for a pending one.
Each displayed value, including each mention of the version, is limited
to 64 characters. Leave the adapter stopped and the files intact. Check
IBKR's orders and executions and give the message to the developer.
For a missing or unknown version, follow
[After a refused report](order-lifecycle.md#after-a-refused-report).

**A fill of another account.** A fill counts towards this account's book
only when it names this account. A fill of another account never explains
this account's shares, cash or commission. Every fill committed in this
run's log is checked (its commission would otherwise be matched to it), in
the order a queued fill is: its version, then its shape, then its account,
so an unread version or a malformed fill stops with its own message, not
this one. In an earlier run's log, every fill the walk reaches is checked,
including the history it reads to complete an order; every fill queued in
the outbox is checked too (a copy under an input ID the engine has already
committed included). For a fill of another account the start or the reading stops with a
message ending `... names another account than the one this adapter is
configured for, ...`. It begins `the engine's durable log LOG cannot be
read at line N: the fill INPUT_ID` for a fill the walk reaches, or `the
fill INPUT_ID in FILE` for one in this run's log, the outbox or the pending file, naming the
file and the input ID. The message never names either account. Leave the adapter stopped and keep the
logs and queue as they are. Check which account the fill belongs to and
which adapter wrote it (each account has its own unit, log and queue),
then check this account's holdings and cash in IBKR and follow the manual
recovery in [re-delivery](redelivery.md).

**One execution under two input IDs.** Each fill names IBKR's execution
ID (`fill_id`). A queued copy of a committed fill under the same input ID
is the same input, and counts once. Two fills that name the same
execution under different input IDs, whether both are committed in this
run's log, one is committed and the other queued, or both are queued,
would count that execution's shares, cash and commission twice. The
adapter does not guess which copy is the engine's: the start or the
reading stops with `the fill "A" in FILE and the fill "B" in FILE name
the same execution "EXECUTION_ID", so its
shares, cash and commission would be counted twice towards this account's
book; ...`. Both input IDs and the execution ID are shown quoted, with any
account number masked and anything long cut; the message never names the
account. The adapter exits 1 and the unit's failure page fires. Leave the
adapter stopped and keep the logs and queue as they are. Look the
execution up in IBKR's executions for the day to see whether it was one
trade or two, then check this account's holdings and cash in IBKR and
tell the developer. Do not delete either copy from the queue by hand, nor
edit the log, to make the start pass. When both copies are committed in
this run's log, the stop stands for as long as this run's log is the one
the adapter reads.

The book basis checks the same thing over every fill it counts, after
this check, a correction of an execution included: the same input ID committed twice in one log, a pair in an
earlier run's log the walk reaches, and a copy kept from the runs before
this one. That stop reads `IBKR execution "EXECUTION_ID" is in the fills
counted since the previous close more than once: ...` and names every
copy and whether their content differs. The steps are the same
([reconciliation](reconciliation.md), "What can go wrong").

A correction of an execution keeps every segment of its ID but the last,
and is never another fill, so a fill whose execution ID differs from
another's only in the last segment stops the start and the reading the
same way. And a queued fill is set aside as a copy only when it carries
exactly the content committed under its input ID: other content under that
ID stops them with `the fill "A" in FILE carries other content than the
input FILE commits under that ID, ...`; check it against IBKR as above.

**A first snapshot committed without its reconciliation.** If the engine
committed the reading's account snapshot but its paired reconciliation is
still queued (a crash between the two), the start stops with
`... has no readable total_cash (unpaired)`. Leave the adapter stopped and
keep the logs and queue as they are. Check IBKR's orders and executions.
Follow the manual recovery in [re-delivery](redelivery.md), settling
unsent orders where it applies, then approve a fresh run with the checked
holdings and USD TotalCashValue. If an input awaits a reply, settle it
against the fresh run with
`sudo -u ti-trader python3 adapter/ibkr/relay.py resolve --run-ended PENDING_FILE INPUT_ID --journal ENGINE_LOG --reason "..."`,
using the fresh run's log and the `id` in the pending file (the stop's message
names the snapshot, which may not be the waiting input); skip that command
when nothing awaits a reply. Then restart the adapter
([restart](restart.md)).

#### A number the engine would not write

The engine writes every number in its durable log so that it reads back
exactly. A number that does not, such as a cash amount written
`1e-400` (too small to hold, so it would read as zero) or
`0.0049999999999999999999` (it would read as `0.005`, a cent more), or
one whose exponent is too large for any decimal, is never read as the
nearest value. The adapter stops with "the engine's durable log ... cannot
be read at line ...", naming the record and the number as written, and
sends nothing. The engine writes its numbers so that they read back
exactly, so such a number means the log was changed or damaged: follow the row for that message
in [Every stop](#every-stop-and-the-command-that-settles-it).

The adapter keeps the earlier runs' bases beside the pending file in
`.basis` (version 7; a file of an earlier version, kept before each
basis needed USD cash, is never taken), but never as evidence: the start and every new or
retried reading walk every required log again. A successful walk for both
historical bases then refreshes the file. The adapter never reads the
file, so a malformed one logs no warning: the next walk for both
historical bases overwrites it, and it is left as it is when either basis
is the running log's own. An OS error writing, syncing or renaming the
refresh stops the adapter with `the kept bases file ... could not be
written`. The previous file stays in place, unused, and the adapter removes
`.basis.tmp` when it can. A JSON encoding error also stops the adapter
but can leave `.basis.tmp` behind.

### How the balances are read

Each read of the account takes IBKR's positions, its open orders and three
balances in one pass: net liquidation, total cash and Excess Liquidity, in
US dollars. The balances come from IBKR's **account updates**: the adapter
subscribes to the account, takes every value IBKR sends for it until IBKR
says the download is finished, then unsubscribes. Each read is a fresh
download, and IBKR lets a program subscribe again as often as it likes.

The adapter used to read the balances from IBKR's **account summary**.
IBKR allows only two of those per connection. On 2026-10-25, with IB
Gateway 10.50, two reads worked and every later one was refused (IBKR's
code 322) for minutes, although the adapter had cancelled each, and the
adapter stopped. Why Gateway refused them is not confirmed. The account
summary is no longer used.

- **Which figures.** Each balance is the figure IBKR sends for the whole
  account (its `NetLiquidation`, `TotalCashValue` and `ExcessLiquidity`)
  in the account's base currency, which must be US dollars. Total cash is
  `TotalCashValue`, the same figure the account summary gave. IBKR's
  separate figures for its securities and commodities segments (the
  `-S` and `-C` names) are not read.
- **How to read a number from IBKR.** The adapter reads monetary values
  as exact decimals (ADR 0019). Its input check accepts only
  decimal text with at least one ASCII digit (`0` through `9`), an optional
  leading sign and an optional decimal point. An exponent may follow with
  `e` or `E`, an optional sign and one or more ASCII digits. For example,
  `1.5E2` means 150. Underscores and whitespace anywhere, even at the ends,
  make the figure unreadable. IBKR's unset marker in exponent form still
  counts as unset.
- **What is unreadable.** Any of these makes that balance **unreadable**,
  never zero:
  - the balance in a currency other than US dollars;
  - the balance given in two currencies, so it is unclear which one is
    the total;
  - an extra row for it labelled `BASE` with a different amount;
  - two different amounts for it in one download. The same amount
    written two ways (`512.30` and `512.300`) is not a difference.
  - any row with a nonnumeric value or IBKR's **unset** marker of either
    sign. Any figure of size 1.7 × 10³⁰⁸ or more (the marker itself is
    about 1.798 × 10³⁰⁸), or one that rounds to that cut-off as the
    engine's number, counts as the marker, and a non-zero figure too small to send
    exactly (it would arrive as zero or with lost precision) is unreadable
    too. So is a figure with so many digits that the engine, which receives
    it as a binary number, would count different whole cents from it than
    IBKR reported (for example `90071992547409.93`, which would arrive as
    `90071992547409.94`). If recording the value at the close (cash plus
    each holding at its official close) would change it by even a fraction
    of a cent, the adapter refuses that valuation, stamps both snapshots
    with the read time and gives the reason in the broker snapshot.
    An unset `SettledCash` row fails the read even when the IRA can accept
    an absent row. An unset cash ledger row, or one
    that names no currency, makes both total and settled cash unreadable.
- **The margin ratio.** The adapter checks each US dollar balance even
  when the other is missing or unusable. A balance too large for the
  engine's 64-bit floating-point numbers is unreadable. Positive net
  liquidation or nonzero Excess Liquidity too small for those numbers is
  unreadable too, by the rule above. When both balances are usable and
  IBKR's net liquidation at the read is positive, the adapter divides
  Excess Liquidity by it using those same numbers. If the ratio is not
  finite or underflows to zero, the adapter marks Excess Liquidity
  unreadable and logs why (`its ratio to net liquidation is not finite`
  or `its ratio to net liquidation underflows to zero`). A genuine zero
  Excess Liquidity stays readable. A saved stream input carries two copies
  of its ID, type, schema version, event time and payload (its own and its
  envelope's); they must agree exactly, type for type: `false` is never
  `0`, `1` is never `1.0`, and a field missing from the envelope is a
  difference. An outbox that holds such an entry stops as unreadable, and
  a staged line that does stops as "the staged batch ... cannot be read".
  An unreadable balance makes the account read incomplete. No margin
  reading is sent that tick, the reconciliation at start or after a
  reconnect stops the adapter, and the day's broker snapshot is read again
  and then refused ("What can go wrong" below). Nothing is sized from that
  read (ADR 0019). IBKR's two-decimal figures should never cause this.

  **At restart**, before retrying, removing or moving any input, the adapter
  checks margin readings, broker snapshots and account snapshots in the
  pending file and every outbox entry. This includes inputs the engine has
  committed and IDs already settled for an ended run. With streams enabled
  it also checks the **whole** staged file of this run's last batch if
  queuing was interrupted or any part remains to queue. That includes
  lines already queued. A crash resume keeps the original run's folder.
  A fresh run skips the earlier run's staged file but still checks any
  copies in the outbox (ADR 0027).

  Startup stops if the pending file changes between reads. It also stops
  if a pending margin reading, broker snapshot, account snapshot or
  reconciliation repeats a field anywhere in the input. A second value
  can hide a zero, even when the last value looks safe. Neither case
  reaches the comparison with the engine's committed input. When such an
  input passes every figure check, startup still stops if any object in
  it, a position or open-order row included, states two names that differ
  only in case ("states ... more than once under the engine's
  case-insensitive match"), or if it states a number more exactly than
  the adapter can hold ("states the number 100.50000000000000000001 that
  the adapter cannot hold exactly"): the adapter would otherwise read, and
  later save, a different figure from the one the file states. Whole
  numbers are checked too: the engine reads every number as a
  floating-point number, so 9007199254740993 (one more than 2 to the 53rd)
  is refused, as is a whole number too large for one at all. Nothing is
  removed, replayed or rewritten. Leave the files intact and give the
  message to the developer. If the pending ID is ambiguous, changes or
  cannot be verified, **check IBKR for any order the input released**.
  The adapter cannot tell you that no orders were released in that case,
  nor when the engine's log holds a release for the input that the
  adapter cannot read ("its log holds a release the adapter cannot
  read").

  These startup reads cover the pending file as the check read it. When
  the check passes, the adapter reads the file again to ask the engine
  for its reply, and a file replaced between the two reads is not held
  to them. Never edit or replace the pending file.

  A saved zero of either sign could have rounded to zero before it was
  saved. The adapter therefore stops on **any readable zero** at restart.
  A zero must also be a zero the file states. The outbox, pending input and
  staged-batch readers refuse any number whose digits are not all zero but
  which reads as zero (`1e-400`, `-1e-400`), in any field of any entry, at
  start and while running. The stop names the file (or the staged line) and
  the number, cut to 40 characters, and nothing is struck, moved, sent or
  rewritten first. The readers also refuse a market-data entry whose saved
  envelope states two field names that differ only in case (`Type` beside
  `type`): the engine would refuse that input and stop its run. These refusals
  leave the files as they were; `resolve --run-ended` and `settle-ended-run`
  refuse the same files, so the fix is the developer's. For a pending number
  that reads as zero despite nonzero digits, the startup message asks you
  to check IBKR for any order the input released.
  A snapshot can list either balance as unreadable. Its placeholder must
  carry no value: absent, `null` or zero, as the engine requires (ADR 0019,
  "An unavailable balance is not zero"); `true`, `false`, text, a list, an
  object, a non-finite number or any other number is refused. The refusal
  shows the offending balance, a non-text event type or an unknown
  `schema_version` in the same way. Numbers, `true`, `false` and `null`
  appear as the adapter read them. A number written with a fraction or
  exponent can change form (`1E5` becomes `100000.0`) or overflow (`1e400`
  becomes `Infinity`). An integer the reader accepts keeps its digits.
  The adapter masks account numbers in text, lists and objects as
  `<account>` and limits each displayed value to 40 characters, including
  the final `…` when cut.
  The other balance, if readable, must still be a stated, finite, nonzero
  number.
  The unreadable list itself may name only `excess-liquidity`,
  `net-liquidation`, `open-orders` and `positions`, in that (alphabetical)
  order, each at most once; any other name, a repeat or another order
  cannot be judged and stops the start. A close snapshot must still state
  its read net liquidation even when net liquidation is listed: zero
  passes, absent or `null` stops. For a snapshot stamped at the close,
  the margin check uses IBKR's net liquidation at the read. As on a fresh
  read, only positive net liquidation calls for division. An unsafe ratio
  or a reading the adapter cannot judge also stops the start. So does a
  saved balance, or a close snapshot's close valuation, that the
  unset-marker rule above refuses: the marker of either sign, a non-zero
  figure too small for the engine's numbers, or a saved whole number the
  engine's numbers cannot hold exactly. A record written by an older
  adapter could hold one. A pending input of any kind, one unrelated to
  margin included, cannot be judged unless it has a non-empty text ID, a
  non-empty text event type and an object payload. For one with no usable ID,
  the start's line about its released orders says to check IBKR for any
  order it released. An outbox or staged entry of any kind cannot be
  judged either unless the type it is sent with (its envelope's `type`,
  or the entry's own `event_type` when it has no envelope) is non-empty
  text under that exact field name, and its payload an object: the engine
  reads the type field case-insensitively, so an envelope stating its
  type only as `TYPE`, or stating none, is refused rather than passed as
  unrelated. The engine reads a payload's field names in any case too, so a
  margin reading, broker snapshot or account snapshot that states a field
  the check reads (`unreadable`, `as_of_close`, a balance or a cash figure)
  in another case, such as `Unreadable` or `Excess_Liquidity`, cannot be
  judged and stops, naming the field.

  The same unset-marker rule covers a saved engine account snapshot
  (`account.snapshot`), which orders are valued against and which the
  engine does not check for the marker itself. Its net liquidation, and
  where its version carries them its settled cash and total cash, must each
  be a stated, finite number the rule accepts, or the start stops, naming
  the input and the field. The check goes by the snapshot's version, not the
  account: version 3 carries no cash figures, versions 4 and 6 carry both,
  and version 7 (written when IBKR gave no settled cash) carries total cash
  only. An unknown version cannot be
  judged and stops the start too. No ratio is taken from these figures, so
  a zero is a balance here, not a stop. The stop message still begins
  "Saved margin readings refused at start".

  The extra full snapshot's two inputs ("The extra full snapshot for an
  urgent sale", below) are known by their type, their ID and what the
  adapter records in them, all together, never by the ID alone. A saved
  input whose ID ends as one of theirs does (`:urgent-snapshot`, or
  `:urgent-snapshot:account.reconciliation`) but is not one exactly as the
  adapter writes it, and is not a retirement exactly as the adapter queues
  one, is refused as "cannot be judged: it ends as an extra full snapshot's
  input does but is not one as the adapter records it". So is an input that
  states an extra snapshot's own reason or reconciliation ID under any
  other ID ("states an extra full snapshot's identity under an ID that is
  not one's"). An input with such an ending whose ID is named as a
  retirement (`order-retired:`), or whose type is a retirement's, is judged
  as a retirement only, whatever else it states: one that is not a
  retirement exactly as the adapter queues one is refused as "cannot be
  judged: it is named or typed as a retirement but is not one as the relay
  queues it", and never dropped as an extra snapshot's input. Every such
  staged line is refused, since a staged line
  carries its batch's run and the adapter never stages one. The same rule
  decides what the clean-up drops, so an input it would drop by mistake
  stops the adapter instead. These checks read the exact field names; the
  engine reads names in any case, so one stated as `Not_As_Of_Close` is not
  seen here, which only leaves the input to be judged as before, and never
  drops a retirement.

  This check covers the adapter's own records present at start. It cannot
  prevent the engine replaying its own log before it listens. It leaves
  the pending input, outbox, hand-over marks and decisions, delivery record
  and staged file unchanged on refusal. See `OutboxInvalid` below.

  With streams enabled, startup reads `.delivered` **before** this check.
  A malformed record or a permission error there stops startup without
  listing orders or asking you to check IBKR. If an input is pending or
  you cannot tell, check IBKR's open orders, executions and order history
  before restarting, even when the message gives no warning.

  **While running**, at the top of every turn and before it drops any
  unsent margin reading or urgent snapshot, retries the pending input or
  sends anything, the adapter checks the pending input and every outbox
  entry again. Some checks of the pending file run only at startup: for a
  change between reads; the engine's field-name check (names it would
  match regardless of case, or could read differently) on the input's
  top-level names, and in a financial input at every depth; and, in
  pending financial inputs, for repeated fields and numbers that cannot be
  held exactly. A field the check reads (`unreadable`, `as_of_close`, a balance or a cash figure) stated in another case is refused
  while running too. A zero is allowed while running. The pending input's ID,
  event type and payload shape, and a broker snapshot's unreadable list
  and placeholders, are checked exactly as at start. A genuine fresh zero
  Excess Liquidity must still reach the engine and count as urgent ([the
  margin-cushion
  alarm](states-and-kill-switch.md#the-margin-cushion-alarm)). A pending
  file that holds JSON `null` or anything but an input object is refused
  here too. At start and while running, if the adapter cannot tell whether
  a pending file is there, it treats it as present.

  **Before moving a part from the staged file to the outbox**, the adapter
  applies the same running rules to every line of that part. This includes
  a part read again from the beginning. If any line fails, the adapter
  lists every refusal, counting lines from 1 at the start of
  `.delivered.staged`. It writes none of the part and leaves the queued
  count unchanged. For example, an earlier build may have staged a stream
  ID with either ending reserved for the extra full snapshot. The identity
  check refuses that part. The [stream reader](market-data.md#a-file-the-adapter-would-refuse)
  now refuses either ending anywhere in a file before the first part
  enters the outbox.

  A missing staged file, a checksum or length mismatch, or a malformed
  entry stops the read before this check with "the staged batch ... cannot
  be read". At startup the adapter also reports operating system errors
  that way. While running, other read errors such as permission denied
  keep the operating system's own message.

  The check at the top of the turn reads the pending file and outbox once.
  A fresh batch's first part goes straight from memory to the outbox under
  the fresh-read rules. Like other fresh entries it can be sent that turn.
  The next turn checks fresh entries only if still pending or queued.

  Only the adapter's loop thread writes the pending file and the outbox
  while the adapter runs, so the cleanup straight after the check reads
  what the check judged. The adapter takes the pending file's lock
  (`PENDING_FILE.lock`) when it starts and keeps it until it stops.
  Every owner command takes that lock before changing any adapter evidence.
  A command that finds it held refuses with "stop it first", changing
  nothing. Some refuse earlier, also changing nothing, for example with
  no input waiting or a journal they cannot use. A second adapter using
  the same pending file refuses to start ("is held by another adapter or
  by relay.py resolve"). No other program adds to the outbox while the
  adapter runs: `retire` adds a retirement entry only while it is
  stopped, and refuses while the lock is held. The outbox's own
  lock (`PENDING_FILE.outbox.lock`) serializes changes. It cannot keep
  another writer out between the running check and cleanup. With the
  adapter and engine stopped, `settle-ended-run` holds this lock from
  its queue read through the removal of retirements. Only reports
  already recorded and still queued at acquisition count alongside
  the ended log. See [re-delivery](redelivery.md#who-runs-the-commands).
  Editing, replacing or removing the pending file, the outbox or the lock
  file by hand while the adapter runs is outside these safeguards. An
  edit between the check and cleanup can go undetected. The adapter
  may drop or send the edited entry before any check has judged it
  (see the `PENDING_FILE.lock` row under "Every stop, and the command that
  settles it").

  A refusal stops the adapter for a person with "Saved margin readings
  refused while running". A pending file or an outbox the adapter cannot
  read (torn mid-write, not readable, or past a reader's limit) also stops
  it for a person, with the reader's own error in place of that heading,
  naming the file. A pending JSON syntax error (`JSONDecodeError`) and
  OS errors keep their types. Invalid UTF-8 in the pending file and
  either reader's `OutboxInvalid` become `WhileRunningRefused`. This
  includes a torn outbox, one with invalid UTF-8, one that is not a list
  or one that names an input or field twice. Any other reader error
  that cannot carry the stop message in its own type also becomes
  `WhileRunningRefused`.

  If a pending file is present or the adapter cannot tell, the input may
  already have released orders. Check IBKR's open orders, executions and
  order history before anything restarts. The last line begins "Saved
  margin readings refused while running:" or "Saved margin readings could
  not be read while running:". It then gives that warning when it applies
  and lists the same files to leave alone as at startup.

  A public failed-unit page omits the journal reason. A private page
  includes at most the first 300 characters of the cleaned last journal
  line, followed by `...` if cut.
  Read the adapter unit's journal for the full warning and file list.

  A refusal at the top of the turn leaves the pending input, the outbox,
  its set-aside file, the hand-over marks, decisions, run, run-ended,
  never-sent, refused and not-handed-over records, the delivery record
  and staged file as they were at the start of the turn. A refusal before
  moving a staged part preserves the pending input, outbox, delivery record
  and staged file **as they were when that check began**. Earlier cleanup,
  reconciliation or recovery of an interrupted batch or move can already
  have changed them. The adapter does not undo those changes.

  The one-line stop "no running judge is wired for the staged move" means
  the adapter lacks the required check. It leaves the part unqueued.
  Check IBKR first if an input may be pending, even without a warning.

  As at every stop for a person, the adapter removes the open
  `.incomplete-read` episode record so a later start never resumes an
  episode that has already paged (ADR 0025, amended 2026-12-14,
  clarification 4). Restarting the same run checks its unfinished staged
  batch again and refuses the same bad lines. Startup skips a different
  run's staged batch. An unreadable file can stop startup with the reader's
  error alone. Leave the adapter stopped, keep the named files intact
  and give the message to the developer.
- **Cash in another currency.** IBKR also sends a cash line per currency
  the account holds (`CashBalance` and `TotalCashBalance`). The engine
  keeps its books in US dollars only. So if one of those lines shows a
  non-zero amount in any currency other than the cash figure's own (US
  dollars), total cash and settled cash are both unreadable, settled cash
  even when total cash is missing or unreadable itself, and the log names
  the currency (`total-cash unreadable: cash in EUR`). A line of zero, or
  a readable `BASE` total line, is fine. Net
  liquidation and Excess Liquidity are still read, since IBKR states
  them in US dollars.
- **Only this read's own download counts.** IBKR's account-update
  messages carry no request number, so the adapter draws the line itself:
  - values that arrive before it subscribes are thrown away;
  - so are values that arrive after IBKR says this download is
    finished. The download's figures stay as they were when it finished,
    even while the read waits for positions or open orders.
  - Before each read subscribes, the adapter waits until no account
    value has arrived for 2 seconds since the last read unsubscribed.
    A value that arrives during the last moment of that wait still
    counts: the adapter takes everything waiting before it calls the
    link quiet, and the 2 seconds start again from that value.
    That clears out anything IBKR sent just before the unsubscribe took
    effect, including IBKR's code 2100 ("API client has been unsubscribed
    from account data"), which can be IBKR's answer to the adapter's own
    unsubscribe. If values keep coming for 10 seconds, even while the
    adapter is taking everything waiting, the link is dropped and made
    again.
  - If the last read gave up before IBKR finished its download, the
    next read first waits for that download's late "finished" message.
    Only a "finished" naming this account counts: one for another
    account under the same login is ignored, and if this account's
    never comes the link is dropped and made again.
- **IBKR's errors.** Any IBKR error with no request number during the
  download makes the balances unreadable, 2100 among them. The only
  exceptions are the five notices IBKR's message-code list calls normal
  and about its data farms: 2104, 2106, 2107, 2108 and 2158. A data farm
  *disconnected* (2103, 2105) or a broken link to IBKR (2110) still fails
  the download.
- **A link lost** during the download voids the whole read, as it always
  has.
- **A download IBKR never finishes.** The adapter always unsubscribes,
  however the read ends. But IBKR's "finished" message carries no request
  number either, so a late one could cut a later read short. What happens
  next depends on when it happened:
  - **At start, or right after a reconnect** (the reconciliation before
    anything is sent): the read is incomplete. When positions or cash are
    what is missing and no order is due, the adapter **waits** and reads
    again ("A reading of positions or cash that stays incomplete", under
    "What can go wrong" below). When an order is due, it **stops** with
    "could not be read in full" after three reads in a row. When only
    something else is missing from the account read (net liquidation, Excess
    Liquidity, an IRA's settled cash, or the open orders in that same read),
    it stops with the same words at the first read; inside the nightly retry
    window it waits instead. The lists of open orders and executions read
    before the account are tried three times ("Right after a start or
    reconnect", under "What can go wrong" below). Start it again once IB Gateway is healthy (the stops table
    below).
  - **Later** (the reconciliation sent to the engine once the link is
    reconciled, the reading after the close, and the broker snapshot read
    with the market data): the link is dropped and made again, and reconciled
    from fresh reads before anything is sent, as for positions or open
    orders cut off the same way. When the reading cut off is the
    reconciliation sent to the engine and an order is due, the third in a row
    **stops** the adapter ("A reconciliation owed after a start or reconnect
    that keeps being cut off", under "What can go wrong" below).
  - Either way, a later read on the same link first waits up to the
    request time limit for the late "finished". If it does not come, the
    link is dropped and made again, and that read is unread.

For a broker snapshot the adapter reads the account twice, with the marks
in between. Both reads must be complete and show the same holdings, open
orders and cash. The adapter then asks for open orders and executions.
If it records an order report or sees a new execution during any of these
reads, it reads again to keep one cutoff (ADR 0019).

Each of the three open-order lists must be a reading of one moment
(ADR 0019, one cutoff). A list is no reading when it shows the same order
both open and finished (for example, `Submitted` and `Cancelled`), whether
by two of its rows or by a row and an order status IBKR sends while the
list is read. A status names no account, so it is checked only against an
order this account's row names in that list. In any of the three lists, a
working status for an order no row of any account names is no reading
either: the list left that order out. An account read that is no reading
leaves its open orders unread and is read again. Nor is any list of an
attempt a reading when an open-order row or "finished" arrives with no
list outstanding during the attempt (a stray, counted in
`open_order_strays`): a "finished" that is no list's own may have ended
each list before its rows, so all three lists can miss the same working
sell and still agree. Because that evidence (the rows and the final list's
own "finished") can arrive only after the final list, the adapter waits
after the final list until no open-order row or "finished" has come for 2
seconds, as the start's reconciliation does, and counts any stray that
arrives in that wait too. An attempt with a stray is withheld like a list
that disagrees, below, on a link that stays up. A link that is never quiet
within 10 seconds, or that goes during the wait, is a different case: it is
a cut-off reading, the link is dropped and made again, and nothing is sent
until a fresh read is complete and reconciled. The final list must also show the same working orders as the
account reads, with the same side, symbol and quantity, because a sale is
sized net of the working sells. If it shows a sell the account reads did
not, or no longer shows one they did, or shows a different quantity, no
snapshot is built from them.

When the final list is no reading or disagrees, the adapter logs the order
numbers and sends no snapshot, even if IBKR also fails to finish its
executions. The adapter keeps the link because the open-order list ended.
After the close it records the reason in the same incomplete-read record
as a cut-off reading outside the nightly restart window. The file waits for
a fresh reading on the next turn. An urgent snapshot reads again after the
5, 15 and 30 second waits, as for an order report between its reads. If
every attempt fails, the next scheduled full snapshot decides the sale
again. An open-order list that never ends drops the link for a fresh one,
also when IB Gateway has lost IBKR's servers meanwhile: the drop then
waits for them to come back.

If any last-trade tick (`LAST`) carries IBKR's unset marker of either
sign, the adapter discards that request's price even if a valid tick
follows. The holding has no IBKR last price from that request: an
unset price is never stated as a mark (ADR 0019).

## The IRAs' adapter: one per account

Each IRA's momentum engine has its own adapter, an instance of one unit
template, `ti-adapter@<instance>.service`: `ti-adapter@trad-ira` for the
Traditional IRA (the Roth IRA's, `ti-adapter@roth-ira`, once that account has
a configuration). Boost keeps its own unit, `ti-adapter-boost.service`,
unchanged, and the template refuses to run as `ti-adapter@boost`. Each
instance has its own:

| | Traditional IRA (`ti-adapter@trad-ira`) |
| --- | --- |
| Client ID | 12, from `TI_ADAPTER_CLIENT_ID` in `/etc/trend-investing/engines/trad-ira.env`; the configuration must say the same or the adapter refuses to start |
| Configuration | `/etc/trend-investing/adapters/trad-ira.json`, created once from the example and never overwritten: Boost's values but port 4003 (the IRA's own Gateway), client ID 12, `"account_snapshot_version": 6` and `"resolve_contracts": true` |
| Account number | the `IBKR_ACCOUNT_TRAD_IRA` line (named by `TI_ADAPTER_ACCOUNT_KEY`) of its own file, `accounts/trad-ira.env`, handed only to it |
| Engine socket and log | `/run/ti-engine-trad-ira/engine.sock`, `/var/lib/trend-investing/engines/trad-ira/<TI_RUN>.log` |
| Stream folder | `/var/lib/trend-investing/data/streams/trad-ira/` (the IRA's data job, `ti-data@trad-ira`) |
| Flex ledger and executions proof | `/var/lib/trend-investing/flex/trad-ira/` (its own Flex reader, `ti-flex@trad-ira`, at 05:45, 06:45 and 07:45 New York time) |
| Its own files | `/var/lib/trend-investing/adapters/trad-ira/` |

It is never started at boot and never restarted by systemd (`Restart=no`),
as Boost's: every start is yours, after its engine and, for a first run,
after the warm-up, and a failure pages you (`ti-unit-failed@`). The order and
the commands are in `docs/runbooks/first-dry-run-day.md`, "The Traditional
IRA". Everything else (the account read, the morning reading and its Flex
proof, the reconciliation, the delivery, dry-run never sending) is Boost's
adapter unchanged.

### Contracts and marks for an IRA

The momentum engine values every order it plans against a **mark** for that
stock as of the close, and its risk gate refuses an order with none
(`missing-mark`; ADR 0026, point 3). Boost's stream has a bar for everything
it marks. An IRA's compact stream does not: it carries bars only for SPY,
IEF, SHY and what you hold, and on a month's last session each ranked
stock's close history instead. A stock newly picked has no bar. So on that
session the adapter marks **every ranked stock**, at its close in that
session's universe snapshot (the same close the engine values it at), beside
the bars; a stock you hold keeps its bar's close.

When sending a released order, the adapter uses `con_ids` if it names the
stock; otherwise it uses the contract that the version-3 `market.mark.recorded`
records for that stock, before the release in the engine's durable log,
name. Every such mark counts, including one the engine refused, so the marks
must all name the same contract, field for field; if they differ, the order
is refused rather than sent on a guess, even when `con_ids` names the stock.
So adding the stock to `con_ids` does not get past a contract that changed
during a run: every later order for that stock is refused in that run. A
fresh run's log starts without the earlier run's marks. The row "can never be
sent as it stands", under "Every stop, and the command that settles it", has
the steps.
A later mark cannot change an already released order's contract.
If both name a contract, their IDs must agree. The sender refuses conflicting
IDs, a recorded contract without a positive contract number, SMART routing,
a primary exchange or USD currency, and a stock neither source names.
Version-1 and version-2 marks do not name contracts. Sending uses the contract
number, stock symbol, STK, USD and SMART; the recorded primary exchange stays
in the journal. Fractional quantities retain D7-F's four decimal places
(ADR 0026). The paper gate and the paper sending switch still apply.
The adapter reads the log its `run.env` names when it starts, so start it
again after every engine restart, as the runbooks do: an adapter left
running across an engine's crash resume would look in the crashed run's
log and refuse a pick the resumed run released.

Each of those marks also says which IBKR contract it is for. The adapter
asks IBKR for each name's contract (`resolve_contracts` on), by its name in
IBKR's spelling (a class share's dot becomes a space: `BRK.B` is asked as
`BRK B`, and only an answer IBKR itself spells `BRK B`, symbol and local
symbol alike, is taken; the mark keeps the name `BRK.B`), and the mark
records IBKR's contract number, SMART (where it was asked), the primary
exchange and US dollars (`market.mark.recorded` version 3); IBKR's last
price is beside it, as for Boost, when IBKR gives one (asked 50 at a time,
inside IBKR's market-data lines). A name gets **no mark** when IBKR answers
with no contract ("No security definition", IBKR's code 200), with more than
one (nothing tells which is meant, so none is taken), with one that is not
that name's own US-dollar stock, or with one whose number differs from
`con_ids` when `con_ids` names it. An answer IBKR has not finished within
`request_timeout` is not a refusal: the name is asked once more after the
rest, and gets no mark only if that second answer does not finish either.
IBKR's own refusal (code 200) is not asked again in that lookup. If the
adapter has to read the account again for the same delivery (at most four
attempts), it looks up every name still without a contract once more, the
refused ones included; what the delivered reading then says is final
(ADR 0026, amendment of 2026-10-29). The journal records each name left
without a mark, with the reason (`market.mark.unavailable`). The adapter
logs a warning for each (`ibkr contract for XYZ not resolved, so it has no
mark and the engine refuses any order for it (missing-mark): ...`), and the
engine then refuses any order for that stock before it is released; it is
never sized on a guess. A link lost while the contracts are asked for
voids the delivery, which is read again once the link is back. On a
month-end morning the adapter asks for a contract for every instrument that
session marks: the 500 ranked stocks, plus SPY, IEF, SHY and any held stock
not among them, so a little over 500. The pacer alone takes at least 12
seconds for that many; IBKR's answers add to it, so allow some minutes. Every one of these requests, the market-data requests for IBKR's
last prices and their cancellations included, goes through one pacer: at
most 40 a second, under IBKR's limit of 50 messages a second, past which
IBKR warns and then disconnects the client. However fast IBKR answers or
refuses, no burst passes it.

At each connection the adapter also logs the server version the Gateway
negotiated (`ibkr gateway server_version=N contract_data=protobuf|text`):
`ibapi` reads IBKR's contract details from protobuf messages from version
205 on and from IBKR's older text messages below it. The adapter's test
doubles are built from both, as `ibapi`'s own decoder hands them over, so
either works; the probe reports which one the live Gateway uses.

### Listing the account's balance keys

Use this to investigate missing balance keys. A missing `SettledCash` is
recorded as unavailable at snapshot version 7 for the configured version-6
IRA adapter; other missing balances still stop the read. It shows the balance names and currencies that
Gateway actually sends for the configured account. It is read-only: it never
places, changes or cancels orders, never requests open orders or positions, and
sends nothing to the engine. It prints no amounts or account numbers, including
in failure messages.

Choose an unused positive client ID, such as 19; never use the adapter's own
ID (12 for trad-ira). The command refuses that ID rather than displacing the
adapter. Stop the account's adapter before the reading, since another
account-updates subscription can interrupt its balance download. Check that no
other diagnostic is reading account updates on this Gateway either.

On the server, use the installed adapter code and its Python virtual environment,
as the adapter service does. The normal server configuration keeps the account
number encrypted on disk (ADR 0028). `sudo ti-unlock` must have run first to
decrypt the root-only copy into `/run/trend-investing/secrets/accounts/`.
This command hands just that file to a temporary
service running as `ti-trader`, using the same credential mechanism as
`ti-adapter@trad-ira`:

```sh
sudo systemctl stop ti-adapter@trad-ira
sudo systemd-run --unit=ti-account-keys-trad-ira --wait --pipe --collect \
  --property=User=ti-trader \
  --property=WorkingDirectory=/opt/trend-investing/adapter \
  --property=LoadCredential=account:/run/trend-investing/secrets/accounts/trad-ira.env \
  /bin/sh -c 'exec /opt/trend-investing/adapter-venv/bin/python3 -m adapter.ibkr account-keys \
  --config /etc/trend-investing/adapters/trad-ira.json --client-id 19 \
  --secrets "$CREDENTIALS_DIRECTORY/account" --account-key IBKR_ACCOUNT_TRAD_IRA'
```

The shell expands `CREDENTIALS_DIRECTORY` inside the service because systemd-run
on Ubuntu 24.04 (systemd 255) does not expand `%d` in command-line arguments.

If the configuration itself already names `account_id`, use this simpler command
instead, from the installed code's directory; omit both secrets arguments:

```sh
cd /opt/trend-investing/adapter
sudo -u ti-trader /opt/trend-investing/adapter-venv/bin/python3 -m adapter.ibkr account-keys \
  --config /etc/trend-investing/adapters/trad-ira.json --client-id 19
```

The reading subscribes to that account's values, waits for Gateway's end marker,
then unsubscribes. After a completed download and successful unsubscribe, it
makes exactly one `reqAccountSummary` request with group `All` and tag
`SettledCash` on this throwaway connection. It always cancels that request,
including after an error or timeout, then disconnects. Each reading has its own
`--timeout` wait, defaulting to 60 seconds. Add `--timeout 90` to allow 90 seconds
per reading. Connection setup has its own configured `connect_timeout`.

Each distinct key and currency is printed once, sorted, followed by the download
result and the keys this adapter configuration needs. For example, a Gateway
that sends only the securities segment's settled cash might print these lines
among its results:

```text
account-keys: key=SettledCash-S currency=USD
account-keys: download ended
account-keys: needed SettledCash MISSING
account-keys: Settled key=SettledCash-S currency=USD shape=9.9
```

The separate `Settled` lines show every key containing that word, regardless of
capitalization, and the shape of its last value for each currency. Every run of
digits becomes a single `9`, so digit counts and amounts stay private. Account
numbers are masked before shaping. After masking accounts and collapsing digits,
the shape is escaped, and every other string IBKR sends that this command prints
(each balance key name and each currency, in the key lines, the `Settled` lines
and the summary rows) has its account numbers masked before it is escaped the
same way, so nothing IBKR sends can start a new line or pass for one of this
command's own status lines. Newline becomes
`\n`, carriage return `\r`, and tab `\t`. Other characters below 0x20, DEL, and
C1 controls (0x80–0x9F) become `\xHH`. The Unicode line and paragraph separators
(U+2028, U+2029) and the direction overrides (U+202A–U+202E, U+2066–U+2069)
become `\uHHHH`. A backslash prints as two backslashes, so a name that really
contains a backslash followed by `n` (printed `\\n`) is never confused with an
escaped newline (printed `\n`). Escaping happens before the length limit, keeping each value shape on
one output line. An empty value prints `shape=(empty)` and a
shape longer than 80 characters is cut to 80 followed by `…`. For example,
`SettledCashByDate` might produce either of these shapes, showing whether it
holds a decimal or a date-and-value structure.

```text
account-keys: Settled key=SettledCashByDate currency=USD shape=9.9
account-keys: Settled key=SettledCashByDate currency=USD shape=9:9.9,9:9.9
```

`Settled keys: none` means no such key arrived. A segment key does not count as
the required unsuffixed `SettledCash`. `present` means the key arrived in at
least one currency. A trading snapshot also requires a usable amount.
`download did NOT end within 60s` means the reading is incomplete. A connection
failure can end the reading sooner, with its reason printed separately.

The one-shot summary prints the count of `SettledCash` rows for the configured
account, then each row's currency, finite-number classification and masked shape.
Rows belonging to other accounts are ignored. For example, a successful reading
can print the following lines.

```text
account-keys: summary SettledCash rows=1
account-keys: summary SettledCash currency=USD number=yes shape=9.9
account-keys: summary ended
```

`number=yes` only shows that IBKR's account summary reports a finite
`SettledCash` value for the configured account. The diagnostic does not hand
this value to the adapter or cure a missing account-updates key. A version-6 IRA adapter records the absent row as unavailable in snapshot
version 7; a version-4 adapter still stops. A switch to `settled-cash` needs
a settled-cash source first.
`number=no` includes empty values,
structured text, NaN and infinity. `summary ended` confirms the summary's end
marker arrived. `summary did NOT end within 60s` appears only when the wait
runs out before that marker arrives.
An IBKR refusal prints `summary refused by IBKR code <code>` with the message
text omitted. A local summary exception prints `summary failed: <type>`.
After either, the diagnostic prints the rows count and any collected rows.

The adapter continues to use account updates for repeated balance reads.
IB Gateway 10.50 answered two summaries per connection and refused every later
read with code 322, even after cancellation. This diagnostic makes its single
summary request on a separate connection.

Exit status is 0 only when the account-updates download ended and every needed
key was present, 1 for a missing key, an unfinished or refused download, or
invalid configuration, and 2 for a connection or cleanup failure. Summary
results are informational and leave that status unchanged. A failure to cancel
the summary counts as a cleanup failure and returns 2. Record the output for
diagnosis before choosing a balance-rule change. Start the adapter again only
after resolving the startup failure.

### The same-day probe

After every adapter install, run the probe on the server the same day,
right after the adapter's first start (lessons L5 and L10: every server
defect of the Boost dry run appeared one per morning). It reads only two
files: the adapter's journal lines for that start and the engine's durable
log.

**`--mode` is required.** State the mode you expect (`dry-run`, `paper` or
`live`). The probe checks the start against that expectation. If you omit
`--mode`, the command names the missing argument and exits 2 before running
any checks. Boost and the Traditional IRA both run in paper now, so the
block below uses `--mode paper`. For a dry-run use `--mode dry-run`, as in
`docs/runbooks/first-dry-run-day.md`, I-8 ("The same-day probe").

```sh
snapshot_version=$(sudo python3 - /etc/trend-investing/engines/trad-ira.config <<'PYTHON'
import json
import sys
with open(sys.argv[1]) as source:
    rule = json.load(source)["execution"]["share_quantity"]
# ADR 0026 D7-F uses version-6 cash snapshots; D7-L is refused at start
# (ADR 0026, "Note (2026-12-23): D7-L is retired").
print({"fractional": 6}[rule])
PYTHON
)
invocation=$(systemctl show -p InvocationID --value ti-adapter@trad-ira)
sudo journalctl _SYSTEMD_INVOCATION_ID="$invocation" --no-pager -o cat >/tmp/ti-adapter-trad-ira.journal
cd /opt/trend-investing/adapter
sudo -u ti-trader /opt/trend-investing/adapter-venv/bin/python3 -m adapter.ibkr probe \
  --journal /tmp/ti-adapter-trad-ira.journal \
  --engine-log /var/lib/trend-investing/engines/trad-ira/<TI_RUN>.log --client-id 12 --snapshot-version "$snapshot_version" \
  --mode paper --expect-batch
```

The command reads the engine's `execution.share_quantity`: `fractional`
requires the fractional cash snapshot version (currently 6). The retired D7-L
(`minimum-lot`) never gets this far: the engine refuses it at start (ADR 0026,
"Note (2026-12-23): D7-L is retired").

What a good dry-run start prints, one line a check, last line `probe: passed`.
In paper the first line says `mode=paper`, with `sending=on` when sending is
switched on. An account snapshot with no settled cash from IBKR shows as
version 7, followed by `probe: ok settled cash unavailable`. If this start
released orders to send, a count of them (`... marked to be sent (paper)`)
replaces the "no order released" line; the order reports say whether IBKR
took them. The probe's
evidence is this start's own: the engine records it checks are the inputs
this start delivered, as its journal lines name them, never an earlier
start's or another run's, and each is checked field by field (a field that
is not valid, a negative net liquidation or a contract without its exchange,
fails naming it):

```text
probe: ok the adapter started: mode=dry-run client_id=12 sending=off ibapi=10.51.01
probe: Gateway server version 205 (contract details read from IBKR's protobuf messages)
probe: ok connected to IB Gateway as client_id=12 (1 time(s))
probe: ok reconciled client_id=12: positions=0 open_orders=0 executions=0
probe: ok queued run=<TI_RUN> files=trad-ira-<last session>.jsonl inputs=<n> (delivered: <n> answered, 0 already committed)
probe: ok account snapshot version 6 as of <time>: net_liquidation <n>, settled_cash <n>, total_cash <n>
probe: ok holdings: none
probe: ok reconciliation journalled (1)
probe: ok <n> mark(s) at version 3, <n> session close(s), the last <time>
probe: ok no order released to be sent and none refused for a missing mark
probe: no decision yet: this start's batch drew no decision; the first is made at the close of a month's last session, from the morning delivery after it
probe: passed
```

The probe prints the **last clock observation** in the journal as
`probe: Gateway clock recheck ...`, `... staleness ...` or `... cross-check ...`,
with the `checked` or `unchecked` verdict and reason. This is an observation,
not a probe pass/fail condition. The check is refreshed **only by a natural
handshake**, at startup or when the link itself reconnects. A healthy link
is never disconnected to check its clock.

`gateway_clock_check_interval` defaults to **43200 seconds / 12 hours** and
must be between **1 and 48 hours**. IBC restarts the joint account's Gateway
nightly at **23:45 New York** and the Traditional IRA's at **23:55**, so the
check is still within the interval at the morning reading; a
Gateway that missed its nightly restart is stale by the next morning.

The morning reading has no clock time of its own. The adapter looks in its
stream folder about once a second while its link is up, and reads the account
when the session's file appears. The data job writes that file: it runs at
**06:05, 07:05 and 08:05** New York on weekdays for Boost and at **06:15,
07:15 and 08:15** for the IRA, and the later runs only matter when an earlier
one could not write it. So an ordinary reading comes soon after 06:05 or
06:15. If the Flex reader's executions proof is not there yet, the reading
waits for it until **09:00**.
The staleness verdict is journalled when it changes (its verdict, reason or check time), not on every waiting step. An expired check uses the
later of Gateway time and receipt time for executions and withholds the
next post-close reading, saying `IB Gateway's clock check passed at
<checked_at> but is older than the interval (<N> hours); only a new handshake
(the Gateway's nightly restart or a reconnect) renews it`. When no check
passed on this link, it says `IB Gateway's clock check has not passed on
this link; only a new handshake (the Gateway's nightly restart or a
reconnect) renews it`.

On a checked link, a first live execution for an order this adapter run
actually sent is passively compared with its callback arrival time. An
absolute difference greater than **5 minutes** makes the link unchecked
immediately and journals both times; the next post-close reading withholds,
naming Gateway's clock. Requested execution replays, unsolicited
redeliveries, and reports for orders this run did not send are never
cross-checked. Reconciliation handles them, and executions on an unchecked
link retain the later-of timestamp rule. There is no historical-age
allowance or calendar-day calculation in the cross-check.

IBKR's order statuses carry no Gateway timestamp to cross-check. In
**dry-run**, nothing is sent, so the passive check never fires: the
**12-hour validity interval** is the only ongoing clock rule there (or the
configured interval). The cached handshake cannot renew itself, and server
time cannot measure Gateway-local drift. Drift within tolerance is not
rejected. It is rejected only once it exceeds tolerance on a qualifying
live report or at a natural handshake; that handshake measures and logs
the current offset and accepts it if still within tolerance. See
[reconciliation](reconciliation.md) for the timestamp rules, withholding
and journal evidence.

The adapter states each batch's outcome from its own accounting, in lines
beginning `ibkr stream batch files=<files>`. While a batch waits for its
reading it says `outcome=waiting reason=<the line the reading logged>`, once
for each change of reason: these are status lines, and there may be several
before the end. It ends with one final line: `inputs=N answered=A struck=S
outcome=delivered` once every input it queued is answered by the engine or
struck off as already committed (a retraction a later file repeats, say),
A + S = N, an input a stop left awaiting its reply and asked for again
included. An `outcome=dropped` line closes a tracked batch only when it
is the dropped run's own: a fresh run that drops an earlier run's batch
never closes its own tracked batch, which still ends with its
`outcome=delivered` line. The `marked dropped` line confirms the change
to `.delivered`. Any inputs in the outbox
remain queued until the adapter removes them in one write. Only then
does it log `struck off unsent`. If the outbox lock refuses the write,
the adapter logs `still queued` and stops for a person. These four
messages quote run names, escape line breaks and mask account numbers
as `<account>` even when a run name looks like a client order ID.

A batch a stop left queued, its inputs still unsent, is taken up
by the next start before anything is asked again, the input that awaited
its reply at the stop included. Its queued and final lines then say
`resumed=1`, and they count the inputs still to settle: those still in
the outbox and those still staged (`inputs=<remaining>`), since the total
the batch was queued with is not kept. A part a stop left in the outbox
but not yet counted is in both, so `inputs=` can count that part twice; its
second copies are struck off as already committed, so answered + struck =
inputs still holds. That holds only for identical copies: a staged copy
that differs from the outbox copy under its ID stops the adapter, and
nothing is struck. The probe passes such a batch when answered + struck = inputs; its
records can be judged by probing the start that queued it (that
invocation's journal). The probe judges the latest batch by that line
alone: delivered with its count adding up passes; waiting, dropped, or no
outcome line at all fails, and a later batch waiting is never covered by an
earlier one delivered. A start that queued none passes only on the
adapter's own word that its stream is caught up: the adapter logs `ibkr
stream no new file since <file>; caught up` once every file of the run is
delivered, and the probe then says `probe: ok no new batch since start;
caught up (...)`. A start still waiting for its reading (`ibkr broker
snapshot waits ...`: the Flex proof, or between attempts) fails, naming
that line, and so does one with no word either way; so does a start whose batch is held for a later session's file (below). Two forms, as the runbook's I-8 states: with
`--expect-batch` on the first day, after a data-job firing and on a
month-end morning (the start must deliver a batch); without it after a plain
restart or a binary install with no new file (the start must say it is
caught up). In
dry-run an order released marked to be sent is a `FAIL`; in paper the
probe only counts them (whether IBKR acknowledged each is in the order
reports). Once this start's inputs drew a decision (for Momentum after a month-end,
for Boost after any session past its warm-up) the second-to-last line names it
instead
(`latest decision: session <close> decided with <n> target(s)`, or
`withheld (<reason>: <detail>)`). With no decision among the start's, the
note says when one is due by the strategy the engine's log header names:
the month-end wording above for Momentum ([momentum](momentum.md), "1. When"),
`no decision yet: Boost decides each session after its warm-up, after the close, from the morning delivery after it`
for Boost ([Boost](boost.md), "The rule in plain words"; "Before the first
decision: the warm-up", where sessions before the first decision session only
feed the readings), and `no decision yet: this start recorded no target
decision` for a log of any other strategy. When this start's latest batch was delivered whole, every input of it answered
by this start (none struck off as already committed, and not a batch resumed
after a stop), and no decision came back, the note says so first and then gives the
strategy's wording: `no decision yet: this start's batch drew no decision; <the
wording above>` (for a log of any other strategy, only `no decision yet: this
start's batch drew no decision`). A batch that was queued but did not reach the engine whole (waiting, dropped or without an
outcome) gets the strategy's plain wording, never "drew no decision": the batch
check names it as a failure. So does a batch with inputs struck off as already
committed, or one resumed after a stop: the probe reads decisions only for inputs
this start answered, so the decision may be in the record already, and the
schedule wording is all the note can say. The note is never a failure itself. No decision is
the normal result for a Momentum batch whose sessions hold no month's last
session ([Momentum](momentum.md), "1. When") and for Boost's warm-up sessions
before the first decision session ([Boost](boost.md), "Before the first
decision: the warm-up"). Only otherwise is it not reassurance: look in the
record for why the batch drew no decision ([Boost](boost.md), "What you see in
the record"). For Boost's paper start, use
`--mode paper --client-id 11 --snapshot-version 3` against
`ti-adapter-boost`'s journal and Boost's log (marks at version 2).

**A batch held for a later session's file.** A batch whose last session is
read only after the next NYSE session has closed too (the adapter, or a
fresh run, started after that close while the file was still undelivered)
cannot stand for either close: its reading is after the next open, and its
read-time stamp, later than the next close, would leave the engine no
snapshot as of that close, so it would withhold both sessions
(`stale-account-snapshot`; [boost](boost.md), step 3). The adapter therefore
holds the batch: it reads nothing for it and sends nothing, logs once
`ibkr stream batch through session <day> held: read after session <next>
closed, it could stand for neither close, so it waits for session <next>
closes file and goes with it as one batch`, and the batch's outcome line
says `outcome=waiting` with that reason (so the same-day probe fails such a
start, naming it). When the next session's file arrives the two files go as
one batch with one reading judged against the newest close, as a morning
delivery does. A resumed run's start or reconnect reconciliation is not
held and goes at once, as before (ADR 0025 point 5); a fresh run's first
reading is the held batch's, so it reconciles then, and one that is not the
book still halts. The hold is judged twice: on the adapter's clock before
the read, and on the reading's own stamp (IBKR's time) after it, so a read
begun just before the next close and stamped after it is held too, not
stamped after that close; a batch held on the stamp is remembered (in
memory; a restart decides afresh), so its later attempts hold without
reading the account again and its `outcome=waiting` keeps naming the hold.
The held session itself is not decided; only
the later one is saved. The hold is bounded: it lasts until the next NYSE
open after the session it waits for has closed (9:30 New York on the next
NYSE day from the calendar, so after a weekend or a holiday, the next
trading day's open), by when that session's file was due from the morning
delivery. That open is judged on the adapter's clock, so a reading IBKR
stamps just before it is not held again. If the file has not come by then,
the hold is released: the adapter logs once `ibkr stream batch through session <day> released from
its hold: session <next> closes file had not come by the next open
(<time>), so the batch is read now; ...` (only when this process held it),
and the batch is read as before the hold. After a reading stamped at its
read time the engine withholds any decision due (`stale-account-snapshot`)
and the reporter pages as in [market data](market-data.md), "When a failed
reading pages you" (runbook D15): for the joint account once for a run of
withheld sessions, for the Traditional IRA once for a run of failed
readings, or as the withheld rebalance when the batch holds a month's last
session. While the batch is held, before that open, no page
comes from the hold itself: for a resumed run each start and reconnect
reconciliation (the Gateway's nightly restart included) still writes the
engine's log, so the reporter's `<account>: no engine heartbeat` does not
page, and for a fresh run the release comes before `-heartbeat-sessions`
sessions have closed. A failed data job pages meanwhile as `<host>:
ti-data.service failed`; a data job that writes no file without failing is
seen in the adapter's log (the hold line, and the batch's
`outcome=waiting`) until the release at the next open, which pages as that
rule says.

## The margin reading during the day

While the market is open the adapter sends the joint account's engine a small
record, `account.margin.reading`: the account, the time, US dollars, the net
liquidation and the Excess Liquidity. Only the margin alarm reads it
([states and kill switch](states-and-kill-switch.md#the-margin-cushion-alarm);
ADR 0026, note of 2026-12-15). No order is ever sized or valued from it.

- **When.** Every 5 minutes from 9:30 New York up to, not including, the
  close: 78 times on a full day, 42 on a 1 p.m. close, none on a holiday.
- **A missed time stays missed.** If the link is down or not yet matched, an
  input waits for the engine, a delivery is part sent, or the time is more
  than a minute past, the adapter waits for the next 5-minute mark.
- **A time already read is never read again.** The adapter checks the
  engine's log, not its memory. If the log already holds a reading for this
  5-minute mark, nothing is read, even after a restart a few seconds later.
  A restart within the minute may retry a failed read or an unsent reading
  if the engine's log has no record of it. At startup and on each turn,
  the adapter logs those unsent readings as `dropped unsent`. A separate line,
  `margin reading dropped copies already committed`, means the engine
  recorded the reading and the adapter removed only the outbox copy.
- **Per engine run.** The check covers one engine log. A fresh engine run
  has a new log, and sends nothing until its first full snapshot is in it.
  If that snapshot lands within the minute after a mark the old run already
  read, the new run may read that mark too. Its alarm reads only its own
  log, so nothing is counted twice in one alarm.
- **All or nothing.** If either value is missing, is not a number, has two
  amounts or is not in US dollars, or IBKR does not answer in time, no record
  is made. A failed reading never stops the adapter, never counts as an
  incomplete account read and asks for no reconciliation. IBKR's "not set"
  marker (the largest number the engine's floats hold, about 1.798 × 10³⁰⁸)
  counts as no value. The adapter's cut-off is lower than the marker itself:
  any figure whose size is 1.7 × 10³⁰⁸ (the code's `1.7E308`) or more, of
  either sign, counts as no value, and so
  does a figure close enough below that cut-off to round to it as the
  engine's number, a non-zero figure too small for the engine to hold
  exactly, or one whose whole cents would change on the way to the engine.
  The same balance and margin ratio checks described under "The margin
  ratio" above apply here, including refusal on underflow to zero.
  Zero or negative net liquidation passes through as read and makes the
  alarm urgent without a division.
- **A download IBKR never finishes stops the readings**, often for the rest
  of the day. IBKR's late figures would carry no request number, so a new
  reading on that connection could pass off old figures as new ones (ADR 0025,
  point 5). Readings start again if the late "finished" arrives, or once the
  connection is made again. The next *full* account read does that, normally
  after the close: it waits up to the request time limit for the "finished",
  drops the link and reconciles. Until then the margin alarm sees nothing new.
- **Time.** The record carries IBKR's own time. One ahead of the server's
  clock, outside the session, or not later than the last reading in the
  engine's log is not sent, so a restart never repeats a second. IBKR's time
  must also fall in the mark's own 5 minutes: a reading of 10:05 stamped
  10:04:59, or 10:10:00 after a slow download, is not sent. If IBKR's clock
  lags the server's for a while, every mark the adapter reads just after it
  can be missed this way. You see it in the journal as `missed` lines in a
  row, each saying `IBKR's time HH:MM:SS is outside the tick it was read
  for`. That time is in UTC, not New York time (the examples above are New
  York time). Nothing pages you for it today: check that the adapter server's
  clock is synchronised, and compare it with the time IBKR reports. The
  Gateway's own clock is not what is compared here.
- **Never late.** The adapter checks queued margin readings and extra
  full snapshot inputs together at startup and at the top of each turn.
  At startup, before releasing any held order report or connecting to
  IBKR, **any pending input file alongside even one such entry stops
  cleanup for a person**. This includes an exact copy, an unrelated input,
  an empty file and JSON `null`. A file the adapter cannot read or whose
  absence it cannot confirm also counts. Cleanup leaves the outbox
  untouched and stops before [replay](redelivery.md#what-it-does). With
  no such entries, the usual replay checks apply. On later turns, cleanup
  leaves the pending ID for replay.

  At startup and on later turns, a margin reading must be an ordinary
  outbox entry. A margin reading in a stream batch is refused as "cannot
  be judged: a margin reading is never part of a stream batch". Before
  resume or cleanup, startup checks this run's unfinished staged batch
  and the outbox. At the top of each turn the adapter checks the outbox
  for a copy with a run tag or stream envelope. Later in the turn it
  checks each part read from `.delivered.staged` before writing that
  part to the outbox. If a reading is queued after those checks, a run tag,
  a stream envelope or an ID beginning with `order-retired:` stops cleanup
  before it removes anything. The adapter
  checks the IDs it would drop and, during a run, the pending ID for
  characters the engine would replace. Before it reads the engine log, it
  compares each entry it would drop with `PENDING_FILE.run-ended`, as the
  drain does ([re-delivery](redelivery.md#what-it-does)): an entry named
  as a settled input must be that input, and one listed behind a settled
  input must equal the listed copy. An ID in `.run-ended` the engine would
  read changed, or any entry named there with other content, stops cleanup
  with nothing dropped, the matching entries included. A match only lets
  the entry on to the next check. It then compares each entry it would
  drop with every input committed under its ID in this run's log.
  The event type, schema version and payload must agree, including
  the JSON number types (`1` and `1.0` differ). The event time can differ.
  The adapter refuses a match if rounding could hide a difference in value.
  An unsafe ID, disagreement, unreadable log or broken record hash chain stops
  cleanup with nothing dropped. Otherwise one outbox write removes all the
  other readings and extra snapshot inputs, both exact repeats and entries
  with no commit. When the loop adds an entry to the outbox, such as a
  fresh margin reading, it copies every entry already queued
  exactly as the file held it, so no later write can round a value before
  cleanup compares it. Only the new entry is written by the adapter's
  encoder.
- **Never one that would waste the automatic sale.** None goes before the
  run's first full snapshot, nor while the latest one could not read the
  positions, the open orders or the net liquidation, nor while it is still
  fresh but has a holding with no price (judged on the adapter's own clock
  before the read, and again at the reading's time, which is IBKR's). An
  urgent reading would then use up the one sale attempt with nothing sold
  (ADR 0019, "Unreadable").
- **Which engine.** Only Boost's, on rules version 1.36.0 or later, with the
  Excess Liquidity thresholds in its configuration. The adapter reads this from
  the run's log. An IRA's engine gets none.

**Install order: the engine first, then the adapter; roll back in the opposite
order.** An older engine refuses the record, and a refusal stops the adapter,
so the adapter checks the version and sends an older engine none: the alarm
then works as before, from full snapshots only. If an engine ever does refuse
a reading, the adapter stops and the reading stays in the pending file.
While the reading remains queued, startup stops before retrying it. Follow
the rows "the engine refused the input" and "a pending input file may be
present" in [Every stop](#every-stop-and-the-command-that-settles-it) below.

**Upgrading from an adapter without the log check.** Two cases can still
give one mark two readings, once, at the upgrade. First, a reading the old
adapter left awaiting the engine's reply can be replayed if no margin
reading or extra full snapshot input remains queued. If the old adapter
had already sent that mark a reading before a restart
within the minute, the engine commits both. Second, an old reading stamped
just before its mark (IBKR's clock lagging) does not count as that mark's,
so a restart within the minute may read the mark again. A second figure can
turn the alarm urgent, or clear it. After the upgrade neither can happen.

What the journal says: `ibkr margin reading of HH:MM UTC missed: <why>; the
next tick tries again` for each one missed. When the reason will still hold at
the next 5-minute mark, the line says instead `no reading until ...` and what
ends it. `ibkr margin reading of HH:MM UTC is already in the engine's log;
not read again` is an info line: the mark was read before a restart. A
warning `... not read: the engine's log holds a reading at HH:MM:SS UTC,
later than this tick (a clock or ordering discrepancy)` means the server's
clock went back or the log is out of order: check the server's clock. When
deciding whether to take a fresh reading, an unreadable log or changed
records give `missed: the engine's log could not be judged`. If the adapter
cannot verify the log before dropping an unsent reading or extra snapshot
input at startup or on a later turn, it stops and keeps all of them.
Once per start it says
`ibkr margin readings are not sent in this run` when the engine reads none.
Missed readings alone do not page you. A full day adds about 67 KB to the
engine's log (78 readings of about 860 bytes).

## The extra full snapshot for an urgent sale

When a margin reading turns the alarm urgent during the day, the last full
snapshot is usually the previous close's, too old to size a sale. The engine
then holds the sale back to 98% (`risk.sale.withheld`, reason
`stale-broker-snapshot`) until a full snapshot read at or after that reading
(ADR 0019, amended 2026-12-15). The adapter (`urgent_snapshot.py`) sees that in
the engine's log and takes **one** full snapshot at once, so the engine can
decide the sale during the session. The engine still makes the decision.

- **What it reads.** As after the close, the adapter reads positions,
  balances and open orders twice around IBKR's last price, then asks for
  open orders and executions. A final list showing an order both open and
  finished, one unlike the account reads, or a stray open-order row or
  "finished" during the attempt ends the attempt without a snapshot
  ("How the balances are read" above). If only executions are
  missing, a balance is unread or the account changed meanwhile, it reads
  again (at most 4 tries, with waits of 5, 15 and 30 seconds). The adapter
  stamps a successful reading at its read time and sends the engine a
  reconciliation and a broker snapshot of that reading. A difference from
  the engine's book can therefore degrade or halt the account, as at a reconnect.
- **It needs IBKR's last price.** During the session there is no official
  close, so the holding is valued at IBKR's last traded price, and the engine
  works out the shares to sell and the limit price from it. If IBKR gives none
  for the holding (no market-data permission, for example), the snapshot fails
  after its 4 tries and the sale waits for the next scheduled one. Check this
  in the paper rehearsal
  ([margin warning runbook](../runbooks/margin-warning.md), "Before live money").
- **One for each alarm.** A new one needs a new urgent alarm: the alarm must
  first drop below urgent. Before it starts, the adapter writes the alarm's
  name in a small file beside the pending file
  (`pending.json.urgent-snapshot`), so a restart never takes a second one.
- **Only once the alarm is in the engine's log**, so the snapshot can't hold
  figures from before it.
- **It waits its turn.** Not while the link is down or not yet matched, a
  reconciliation is owed, a delivery is part sent, an input waits for the
  engine, or a trade waits for its commission. An order merely working at IBKR
  does not hold it: the snapshot lists it, and the engine takes it into account.
- **Only during the alarm's own session.** A snapshot stamped at or after 4
  p.m. (1 p.m. on a half day) would be later than that close's own snapshot and
  spoil it, so it is thrown away. So is one IBKR stamps on a later New York
  date than the alarm's reading, even with the market open then (`IBKR dated
  it on a later New York date than the alarm's reading`): IBKR's stamp is
  taken after the read, so it is checked again then. The delivery after the close still compares
  its holdings and `cash_drift` with the same previous close. `unexplained_cash`
  counts from the last reconciliation whose cash the engine explained, and that
  can now be this one, as it can be a reconnect's. Where the book states no
  cash, Boost's default, the engine compares none and it still counts from your
  starting book.
- **If the read fails**, nothing is sent and it isn't tried again for that alarm. The
  page stands, and the next scheduled full snapshot decides the sale again. The
  adapter keeps running, and this failure neither starts nor ends the "waiting
  for a complete IBKR reading" page. If IBKR never finished its positions or
  open orders, the link is made again and matched, as after any such read.
- **If the engine refuses it**, either the reconciliation or the snapshot, the
  adapter stops, and you are paged. That input stays in the pending file.
  While either input remains queued, startup stops before replay. Follow
  the rows "the engine refused the input" and "a pending input file may be
  present" in [Every stop](#every-stop-and-the-command-that-settles-it)
  below. A refusal or processing-failure mark on either input stops for a person, with no
  fresh run from that log yet; the row "awaits its reply from an earlier
  engine run" applies only to a fresh run started from a log with no such mark.
- **Never late.** Before dropping unsent inputs on the next turn or start,
  the adapter checks the queued reconciliation and snapshot together with
  any queued margin readings [as described above](#the-margin-reading-during-the-day).
  At startup, any pending input file stops this cleanup. On later turns,
  cleanup leaves the pending ID for replay.
  It checks every other queued margin reading and
  extra snapshot input. If any of those entries disagrees with `.run-ended`
  or even one committed input under the same ID, cleanup drops none of them
  and the adapter stops. A malformed or unreadable `.run-ended` also stops
  cleanup, as does an unsafe ID in that file, an unreadable log or a broken
  record hash chain.
  If only the awaiting input's ID disagrees with
  `.run-ended`, cleanup can drop the others first; replay then stops
  before that input is asked for again, and it stays queued.
  Only the extra snapshot's own two inputs qualify. The check of saved
  inputs ("The margin ratio", above) stops the adapter at anything else
  whose ID ends as theirs does. A retirement named after one gets the same
  check at IBKR as any other retirement ("A queued retirement is checked at
  IBKR before it is sent", below). Only an input already handed to the engine
  and still awaiting a reply is asked for again, byte for byte (ADR 0027,
  section 4). If the adapter stops after settling the reconciliation but
  before sending the snapshot, the engine keeps the reconciliation alone
  (as after a reconnect), and the sale waits for the next scheduled snapshot.
- **What waits meanwhile.** The waits between tries add up to at most 50
  seconds, and each try's own reads are on top, as for the reading after the
  close. IBKR's messages are still taken in, overdue commissions and the clock
  of the 60-minute page are still checked between tries. A margin reading due
  in that time may be missed, and an input recorded meanwhile goes to the engine
  when the read ends. It never starts with an input or order already waiting.
- **A fresh run does not carry the alarm on.** It starts with the alarm clear,
  and the adapter looks only at the running engine's log. So if you start a
  fresh run while an urgent sale waits, no extra snapshot is taken and the
  journal says nothing about it. The new run's first full snapshot, normally
  after the close, raises the alarm again if the cushion is still urgent and
  decides the sale from its own figures; margin readings start only after that
  snapshot.
- **If the engine's log can't be judged** when deciding whether a fresh
  snapshot is due (for example, a record in a version this adapter does not
  know), no extra snapshot is taken. The journal says once what was wrong,
  and the adapter looks again when the log has a new record. If the log
  cannot be verified before cleanup at startup or on a later turn, the adapter
  stops with those inputs still in the outbox.

What the journal says (`journalctl -u ti-adapter-boost`): `ibkr extra full
snapshot begun`, then `recorded for the engine`; or `waits: <why>`, `not taken:
... no longer waits`, `dropped unsent`, or `not sent: <why>; it is not tried
again for this alarm`. While the alarm is urgent, a `dropped unsent` or
`not sent` warning for the snapshot means the sale is still waiting. Follow
the [margin warning runbook](../runbooks/margin-warning.md), "An urgent alarm".
At startup and on later turns, `dropped copies already committed` lists
the inputs the engine already recorded. If it committed the snapshot, it may already have released
the sale. If it committed only the reconciliation, the snapshot can still
appear in a separate `dropped unsent` warning. If both inputs are still
queued, neither awaits the engine's reply and neither was committed, the
warning names both. During a run, a reconciliation still awaiting its
reply is kept for [replay](redelivery.md#what-it-does) and left out of the
warning, which then names only the snapshot. Each line names every input after its kind,
`reconciliation` or `snapshot`, since a long ID is cut before the part
that tells them apart.

This adapter is on the server since 2026-12-16, but the extra snapshot is not
taken there until an engine on rules 1.40.0 or later is installed. Until
one on rules 1.36.0 or later is, the alarm gets no margin readings either and
sees only the full account reading, normally after the close. Roll the adapter
back like any adapter; the small file can stay, since an older adapter ignores
it.

## What runs today, and what does not

What of the adapter is built, and what is not, is in the one table in the
[README](README.md#built-today-and-not-built-yet). The first-paper-order
runbook marks the steps that wait on unbuilt pieces.

## The send-verdict record

Built, not yet wired: nothing in the adapter calls it, so no order is sent,
held or refused differently because of it. It is the record ADR 0026's
amendment of 2026-12-24 asks for while the adapter's own check runs beside
the mirrored one on paper (decision 8, and the hard-limits proposal's
"Migration", step 2: record both results and preserve existing logs and
refusals).

- **The file.** `pending.json.verdicts`, beside the pending file. One line
  per decision on an order: the mirrored check's outcome as it was given,
  and, in this first version, "not built" for the adapter's own check, and
  "not compared" for any disagreement. No account number is written: the
  mirrored check's limit and detail are masked, and any other field that
  holds the configured account, or anything shaped like an account number,
  is refused and nothing is written. Every text is kept to one line, with
  no control or text-direction character. The run ID (`run`) may be null.
  When given, it follows the same rule as input, order and instrument IDs,
  including order IDs in the list of reservations. Each ID must contain at
  least one character. Only printable ASCII characters are allowed, with
  no spaces, so invisible characters and Unicode look-alikes cannot make
  two different IDs look the same.
- **Created once, never replaced.** No step creates the file yet. The
  upgrade step, when it is built, will create an empty file and refuse if
  anything is already there, a link included. A refused creation is not an
  error to clear by removing the file: an existing file, even an empty one
  from an earlier attempt, is kept and used as it is. Nothing deletes,
  empties, rewrites or renames the file, after a migration review or ever
  (AGENTS.md rule 6). Removing it is not a step of any procedure.
- **Read strictly.** A torn last line, a field stated twice, an unknown
  version, a gap in the line numbers, a field it does not know, a time not
  written as the engine writes it (`2026-01-05T14:30:00Z`, or with a
  fraction such as `2026-01-05T14:30:00.25Z`), an input sequence of 0, a
  quantity with more than four decimal places or larger than the engine
  can write, a side other than buy or sell, a pass the mirrored check
  could not have given (a risk-reducing buy, or, unless it is a
  risk-reducing sell, a pass without a fresh reading or without the
  input's sequence and time), an order
  whose mode, input sequence or input time, instrument, side, quantity or
  risk class changes between attempts, a retry under a different
  configuration than an earlier attempt named (a new run is allowed: a
  resend after a restart is one), or an account
  number in any text (the configured account included, whenever the
  account is known) makes the whole file
  unreadable, and nothing more is added to it until a person has looked.
  When the account is known, the error message masks it too.
  Anything at the path that is not a plain file (a pipe, a folder) is
  refused at once, without waiting. Removing whole lines from the end
  cannot be detected from the file alone.
- **One writer at a time.** Each write must happen while the relay holds
  its exclusive close lock (that wiring is a later step). Two writes at the
  same moment would leave two lines with one number, and the file would
  then be refused for good: it fails closed, it does not guess.
- **After a crash or a failed sync or close.** The line may already be in
  the file even though the write was reported as failed; after a failed
  close it is, whole and saved to disk. Writing the same decision again as
  a first attempt is then refused, because the order already has attempt
  1. Writing it again as a resend, held retry or re-check is accepted, and
  would count one decision as two attempts that the record cannot tell
  apart. The record does not stop that resend, so the caller must not
  retry until a person has read the file. The file
  is kept as it is and a person reads it to decide what happened; there is
  no automatic repair.
- **Orders and attempts are counted apart.** A resend, a held retry and a
  re-check after a refusal each add a numbered attempt to the same order.
  A passed line is never proof an order was sent; when one order has more
  than one passed attempt, the record says so (ambiguous) and does not pick
  one.

## The saved order number

Every order goes to IBKR under an order number, and IBKR's own numbering
restarts low and has come back on later days. A number used twice could
hide one order behind another. So the adapter keeps the highest number its
client ID has used in a small file beside the pending file,
`PENDING_FILE.order-id` (on the server
`/var/lib/trend-investing/adapters/<instance>/pending.json.order-id`):

`{"version":1,"client_id":12,"order_id":41}`

- **Which number an order gets.** The highest of IBKR's next valid number,
  the saved number plus one, and one above the highest number in the runs
  the adapter read at start. The saved number covers the older runs a fresh
  run no longer reads.
- **Saved first.** The number is on disk before the order is handed to IB
  Gateway. If the adapter stops in between, that number is wasted and never
  used again. It never goes down.
- **If the save fails**, the file may still hold the new number. This
  attempt handed nothing to IB Gateway. Leave the adapter stopped, mend
  the disk and check IBKR's open orders, executions and order history for
  the client order ID in `orderRef` before choosing a command. If any check
  is incomplete or unclear, leave the adapter stopped and ask. Follow the row
  "could not be saved as used in" under [Every stop, and the command that settles it](#every-stop-and-the-command-that-settles-it).
- **No file** is normal only until the adapter first has a number to save.
  At a start with no file it goes by the runs it reads, and saves the highest
  number it finds in them. If it finds none, it writes no file until its next
  order, so the file can be missing over several starts. The adapter cannot
  tell a deleted file from one never written, so never delete it, and never
  put back an older copy.
- **A file it cannot trust** stops the start, before the engine or IBKR is
  contacted: one that cannot be read, is not exactly as the adapter writes
  it, or names another client ID. The stop names the file. The adapter never
  repairs or replaces it.

The file names no account. A number carried to another account is at worst
too high, which is safe.

### When the file is corrupt

The message is "the saved order-ID mark ... cannot be read" or "is not a
mark as this adapter writes one". Nothing was sent. This is the one adapter
file you write by hand, and only this way, with the adapter stopped.
`UNIT` is `ti-adapter-boost` or `ti-adapter@trad-ira`, and `INSTANCE` is
`boost` or `trad-ira`.

1. Keep the bad file:
   `sudo mv /var/lib/trend-investing/adapters/INSTANCE/pending.json.order-id /var/lib/trend-investing/adapters/INSTANCE/pending.json.order-id.bad`
2. Find the highest number used, with both commands below. `CLIENT_ID` is the
   `client_id` in `/etc/trend-investing/adapters/INSTANCE.json`. Each command
   prints one line, the earliest day it found and the highest number, for
   example `first 2026-12-01T14:31:02Z highest 41`.

   Run both from `/`, so start with `cd /`. From ubuntu's home folder `find`
   cannot read the current folder: it prints a permission error and the
   summary comes out empty.

   The engine's logs hold IBKR's reports, in every run's log, set-aside ones
   included. One line can name several orders, and every one is counted:

   ```sh
   sudo -u ti-trader find /var/lib/trend-investing/engines/INSTANCE -type f -exec grep -ahE '"order:[0-9]+:[0-9]+"' {} + |
     LC_ALL=C awk -v c=CLIENT_ID 'BEGIN { id = "\"order:" c ":[0-9]+\"" }
       { s = $0; n = 0
         while (match(s, id)) { split(substr(s, RSTART + 1, RLENGTH - 2), p, ":"); if (p[3] + 0 > h) h = p[3] + 0; n++; s = substr(s, RSTART + RLENGTH) }
         if (n && match($0, /"event_time":"[^"]*"/)) { t = substr($0, RSTART + 14, RLENGTH - 15); if (!f || t < f) f = t } }
       END { print "first", f, "highest", h }'
   ```

   The adapter's own log has one line for each send, but the server drops old
   lines:

   ```sh
   sudo journalctl -u UNIT -o cat --no-pager | grep "ibkr sent" |
     sed -E 's/^([^ ]+) .* order_id=([0-9]+)$/\1 \2/' |
     awk '{ if (!f || $1 < f) f = $1; if ($2 + 0 > h) h = $2 + 0 } END { print "first", f, "highest", h }'
   ```

   Go on only if all three hold. If one does not, a higher number may be
   missing: leave the adapter stopped and ask. Do not guess.

   - Neither command printed anything else. An error line, such as one
     starting `find:`, `grep:` or `journalctl:`, means something was not read,
     even if a number follows.
   - At least one command printed both a day after `first` and a number after
     `highest`. One that left either empty does not count here, but step 3
     still uses any number it printed.
   - The earliest `first` among the commands that count is exactly the day of
     the account's first paper order in this manual: 2026-11-24 for `boost`,
     2026-12-01 for `trad-ira`. A later day means older records are missing.
     An earlier day means a send this manual does not record: paper trading
     had begun, with sending on, before those days (2026-11-20 for `boost`,
     2026-11-30 for `trad-ira`).

   No date check can see a log missing from the middle of the history.
   Running both commands, and adding 1000 in step 3, makes that less of a
   risk but does not rule it out.
3. Take the larger `highest`, or any larger `order_id` still readable in the
   bad file, and add 1000. A number too high is harmless; one too low can be
   used twice.
4. Write the file with that number and the `client_id` in
   `/etc/trend-investing/adapters/INSTANCE.json`. For client ID 12 and number
   1041: `echo '{"version":1,"client_id":12,"order_id":1041}' | sudo -u ti-trader tee /var/lib/trend-investing/adapters/INSTANCE/pending.json.order-id`
5. Start the adapter. Its next order goes out as 1042, or higher if IBKR's
   next number is higher.

Do not just move the bad file away and start: the adapter would take it as a
first start and go by the runs it still reads.

## Every stop, and the command that settles it

The adapter is built to stop, and send nothing more, whenever it cannot be
sure what happened. A stop in a paper account costs nothing. Four rules
hold for every row below: do not place the order by hand at IBKR; stop the
adapter first (the commands refuse while it runs); never edit a log, a
`.handover` file or any number, except as "When the file is corrupt", above,
says; if unsure, stop, look at IBKR and ask.

From rules 1.46.0, a refused broker snapshot or reconciliation stops the
engine. The adapter checks each log at startup and each committed group
as it follows the running engine. It stops for a person on a marked
snapshot or reconciliation, on any refusal mark it cannot fully
validate against its own group, even on a fill, or on any committed line
that repeats a key. Leave the log in place.
Do not quarantine it.
[Stop for a person](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation): keep both stopped and the log and the adapter's pending input unchanged; there is no built route on from that log yet.

In the commands, `PENDING_FILE` is the adapter's pending file (named in the
stop message), `ENGINE_LOG` is the engine's durable log (its `-log` file)
and `CLIENT_ORDER_ID` is the order's tag, which IBKR shows as the order
reference. On the server, run the commands from `/opt/trend-investing/adapter`
as the [owner of the adapter's files](redelivery.md#who-runs-the-commands).
Every command refuses root and other users. Where a row abbreviates a
command, start it with `sudo -u ti-trader python3 adapter/ibkr/relay.py`
and include `--reason "..."`. The stops for a socket closed before
`placeOrder` and a failed order-number save print all three commands.
Run only the one that matches what you found, with the pending file's
path in place of `PENDING_FILE` and a reason that records what IBKR showed.

If an order may have reached IBKR, [check IBKR first](../runbooks/first-paper-order.md#d2-the-program-stopped-while-sending).
Before choosing any command, check open orders, executions and order
history for `orderRef` equal to `CLIENT_ORDER_ID`. If any check is incomplete
or unclear, leave the adapter stopped and ask. For a refusal before sending,
see [expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal).

`--resend` needs one thing more for an order the engine released on a fill, a
cancel or a refusal (a rebalance's buys after its last sell, say): add
`--journal ENGINE_LOG`, or it is refused.

| The adapter stops with | What it means | What settles it |
| --- | --- | --- |
| `adapter stopped: ResolveRefused: daily book in <log>, input <id> has no readable total_cash` (or `cumulative book`) | The adapter cannot establish the book's cash in USD. The reason `not a number` covers a bool, any text (including numeric text), `NaN`, `Infinity`, IBKR's unset marker or a figure that cannot be sent exactly. The adapter exits 1. The failed unit pages urgently and does not restart automatically. Read the private reason with `journalctl -u ti-adapter-boost` or `journalctl -u ti-adapter@trad-ira`. | While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply. If the reason is `not an object`, `invalid unreadable list`, `ambiguous total_cash`, `not a number`, `missing currency`, `empty currency`, `currency not text`, `currency '<code>'`, `ambiguous currency`, `listed unreadable with a value` or `malformed pairing`, the earlier log's evidence is malformed or the cash is in another currency, and the message says "approve nothing and ask the developer". Keep every file intact and ask the developer before approving anything. Only for `missing`, `null`, `listed unreadable` or `unpaired` does the message say to approve a fresh run, and those are reported only for a reading with nothing else malformed and no currency other than USD (cash listed unreadable must carry no value other than zero and an empty currency; a reconciliation that is JSON `null` is `not an object`): keep the evidence intact, check IBKR and approve a fresh run with `-positions`, `-cash` and `-currency USD` ([starting a fresh run](restart.md#starting-a-fresh-run)). Follow the settlement steps there for any unanswered input or unsent order. |
| "was being handed to the broker when the adapter stopped" | It stopped mid-send, and IBKR shows the order neither open nor executed. It may have arrived and been cancelled, or never arrived | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Look at IBKR's order history for the reference. Seen at all: `sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE CLIENT_ORDER_ID --sent --reason "..."`; if IBKR shows it cancelled or expired, the engine is not told, so go on to the engine side (below). No trace, and released today: `--resend` instead, then start the adapter the same day, more than 5 minutes before the session's close (from then on the adapter retires the order instead: [order lifecycle](order-lifecycle.md), "An order IBKR can never accept"). No trace, but released on an earlier day: `--resend` is refused, so check IBKR's history for every day since. Still no trace: if `PENDING_FILE.not-handed-over` names this order, use `--not-handed-over` (the next row); if not, `--sent`. Either way it is never sent again and the engine still waits for it, so go on to the engine side (below) |
| "so nothing was handed to IB Gateway" | The connection closed just before the order went out, or the check of the server's clock against IBKR's no longer held at the hand-over: it was more than 2 minutes old, the server's clock had been changed, or the two clocks were more than 5 minutes apart (the message says which). This attempt gave IBKR nothing. "About to send" stays written, and the relay records the failed attempt in `PENDING_FILE.not-handed-over` if it can. If the message also says "could not be saved as used in", follow that row below | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If the message names a clock that is wrong, mend the server's clock first: no order goes out until a check passes. Even if the clock message says IBKR cannot have the order, an earlier attempt may have reached IBKR. Check IBKR's open orders, executions and order history for `orderRef` equal to `CLIENT_ORDER_ID` before choosing a command. If any check is incomplete or unclear, leave the adapter stopped and ask. If IBKR shows the order at all, use `--sent` ([paper trading](paper-trading.md), "IB Gateway closed the connection as an order went out"). If there is no trace and the order was committed in today's session (New York date) and is still wanted, use `--resend`. Add `--journal ENGINE_LOG` if a fill, cancel or refusal released the order. The permission expires that day. Start the adapter the same day as in the row above. If there is no trace and either it is a later day or the order is no longer wanted, use `--not-handed-over`. If the relay did not record the failed hand-over, `--not-handed-over` is refused. Leave the adapter stopped and ask in that case. After `--not-handed-over`, or after `--sent` for an order IBKR shows cancelled, expired or with no trace, follow the steps for [the engine side](#the-engine-side-of-an-order-ibkr-will-never-report-on): `resolve` alone leaves the engine waiting for an IBKR report that will never come. |
| "was closed during placeOrder, so whether IBKR has the order is not known" | The connection closed as the order went out. It may have arrived | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** As the first row |
| "was allowed to be sent again on" | A `--resend` permission from an earlier day: it expires with its day | Check IBKR's history for every day since. Seen at all: `resolve ... --sent`. No trace: if `PENDING_FILE.not-handed-over` names this order, `resolve ... --not-handed-over`; if not, `--sent`. With no trace, then the engine side (below) |
| "was released for the session of ... not today's" with "its session is over" | No stop: the order was due on a day the link was down, its limit was for that day, so it is never sent. The adapter retires it by itself (the owner's decision of 2026-10-22), journals the retirement for the engine, and goes on; you get a routine "order ... retired (session over)" message | Check IBKR open orders and executions by orderRef, as that message's phone instruction asks ([order lifecycle](order-lifecycle.md), "An order IBKR can never accept"); nothing more unless it was a momentum sell with shares unsold: then the urgent sell-ended page follows ([missed rebalance](../runbooks/missed-rebalance.md), "A sell that ended without filling in full") |
| "has no session it was released in", or "was released for the session of ... not today's" with "settles it with relay.py resolve --never-sent" | The order's session could not be read (the first message), or is a later day than today (the second): not a session that is over, so it is not retired | A fault: investigate (the first message on a fill or a cancel: [re-delivery](redelivery.md), "What can go wrong"). Only use `--never-sent` if the refusal meets the conditions in [expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal). Then follow the engine steps below |
| "released order quantity scale does not match adapter account policy" | The engine and adapter quantity policies differ; nothing was handed to IBKR | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Stop the adapter, complete the engine/adapter migration in [first dry-run day](../runbooks/first-dry-run-day.md), including `account_snapshot_version: 6` for D7-F, then restart. Do not retire a valid release to fix this configuration mismatch |
| "can never be sent as it stands" | Not a limit order, a fractional quantity on a whole-share account, more than four decimal places, or no usable contract number for the stock (none is named, the recorded one is invalid or differs from `con_ids`, or, for an IRA, the run's marks name more than one contract for it): the configured account cannot send it, so the adapter stops at it at every start; you are paged "order ... not acknowledged". If the message holds `adapter-limit:`, see the next row | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Find the cause (a missing contract: add it to `con_ids`, a new configuration; "recorded marks name more than one contract": the stock's contract changed during the run, and `con_ids` does not help; anything else is a fault), then `retire ... --by <your name> --reason "..."` as `ti-trader` ([operator](operator.md), "Retiring an order the adapter can never send") and start the adapter. For marks that name more than one contract, also start a fresh run you approve (`docs/runbooks/durable-log.md`, "Restarting an engine") before the next rebalance, once no order of this one is working at IBKR: until then every later order for that stock stops the adapter the same way |
| "can never be sent as it stands (adapter-limit:...", with a limit's name | The adapter's own check of the hard limits refused the order before "about to send". It stops at it at every start, even after the order's session is over, and you are paged as above | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Find the limit in [momentum](momentum.md), "The hard limits in plain words", and report the defect. Then `retire ...` as in the row above, and start the adapter |
| "adapter-limit:configuration" | The adapter cannot use the engine's configuration file: it is missing, unreadable or not the one this run started with. Normally it stops at start. Nothing is sent | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Point `--engine-config` at the file the engine runs with, then start the adapter. Do not retire an order for this: the order is not at fault |
| "was settled as never sent, but IBKR shows", or "was settled as never sent, but the adapter's record says IBKR showed" | IBKR shows an order the relay marked never sent, including a retired order. It also comes just before a queued retirement is sent with no input waiting: the adapter reads IBKR's open orders and today's executions again first, and if IBKR shows the order (the first wording), or its record already says IBKR did (the second wording, with nothing read at IBKR), the retirement is kept in the outbox, unsent, and the adapter stops at it again at every start, whatever IBKR shows then ("A queued retirement is checked at IBKR before it is sent", below) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** `resolve ... --sent` (the only decision accepted; it strikes off every retirement of the order and works with no input waiting), then reconcile |
| "does not match it to one order and its retiring input" or "is named or typed as a retirement but is not one as the relay queues it" | A queued retirement the relay cannot match to one order and the input that retired it (a malformed entry, no retirement recorded, an entry naming another input, a last decision or mark the check does not accept). Nothing was read at IBKR, sent or struck off | Leave the adapter stopped, change no file, and give the message to the developer. Only when the message names `settle-ended-run` (a settlement of an ended run stopped part way) run `relay.py settle-ended-run` again for that log to finish it |
| "is not among the accounts this IBKR login manages" | The Gateway is logged in to another login than the configured account's; nothing is sent | Compare the configured account with the paper account the Gateway logged in to. A corrected account is a new configuration and a new run |
| "which is none of", "not an object of marks" or "is not JSON", naming the `.handover` file | The hand-over record holds something the adapter did not write | Restore it to the adapter's own marks, then settle each "handing-over" order with `resolve` ([re-delivery](redelivery.md)) |
| "is not JSON" or "is not a refusal as the relay writes one", naming the `.refused` file | The refusal record holds something the adapter did not write; every start stops, and the file is never replaced or removed | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** No command gets past it, and never delete, edit or move it: restore it only from a snapshot copy that is exactly what the adapter last wrote for the waiting input: every field matches its source (the input's latest "can never be sent as it stands" stop for the order ID and the reason, and `unsendable` must be `true`; the waiting input in the pending file for `input_id`; the engine's log for `order`; a field whose source is missing or unreadable cannot be checked, so the copy fails), and no later fault at an order could have replaced it (one after a hard-limit refusal that names that order cannot; any other can); otherwise check IBKR and tell the developer ([re-delivery](redelivery.md), the row for the `.refused` file) |
| "is held by another adapter or by relay.py resolve", or "stop it first" | Another process has the pending file | Stop that process. Never delete the `.lock` file |
| "check the adapter's folder", naming `PENDING_FILE.lock` | The adapter and owner commands refuse a lock they cannot open safely, a symbolic link, a file with another hard link or anything other than a regular file. They never wait on a FIFO. After taking the lock they check that the path still names the same file, with one hard link and the owner it had when opened. A lock removed or replaced after that check is not detected while the adapter runs. Another process could then lock a different file at that path. The folder belongs to the adapter's user (`ti-trader`) and has mode `0750`, so only that user or root can remove or replace the lock | Leave the adapter stopped and ask the developer to check the folder. Never delete or replace the lock file by hand. Like editing the pending file by hand, this is outside the adapter's safeguards |
| "outbox lock" naming `PENDING_FILE.outbox.lock` or `OutboxLockError` | The writer could not open, inspect, lock or verify the file. It must be a regular file with one hard link, distinct from the locks already held. The path must still name that file after locking. A replacement before open or after this check can escape detection. The failed operation never began. Earlier steps, including a sent finding, a run-ended settlement or a batch drop record, can stand with entries still queued. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Leave the adapter stopped and all files intact. Never remove or replace a lock or edit the queue. Check IBKR and have the developer investigate the named step and [what was recorded](redelivery.md#who-runs-the-commands) before retry, restart or approval. An unchanged applicable `.never-sent` line still counts. |
| "retried with other content" or "committed with different content" | The adapter sent a changed input under a used ID | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** A fault in the adapter: find why before starting again |
| A stop for IBKR correcting a trade (two execution IDs differing only at the end) | Recording the correction would count the shares twice; it stops at every start while IBKR still repeats that day's trades, until you acknowledge it | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** `sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-correction PENDING_FILE --journal ENGINE_LOG CORRECTED_EXEC_ID --corrects ORIGINAL_EXEC_ID --reason "..."`, then reconcile. If it says the original "was never recorded as a fill", reconcile by hand instead |
| "after the order was recorded as" (a trade on an order already ended) | IBKR reports a trade the engine cannot record, since the order ended | `sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-late-fill PENDING_FILE --journal ENGINE_LOG EXEC_ID --after CLIENT_ORDER_ID --reason "..."`. The trade is never a fill, so the account then differs from the engine's book by its shares: follow `docs/runbooks/reconciliation.md` |
| "after reporting it" (another status, not a trade, on an order already ended) | IBKR showed an ended order changing. It is not recorded | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** No command settles it: there is no trade to acknowledge. Check the order in IBKR and reconcile, then start the adapter ([paper trading](paper-trading.md), "What can go wrong") |
| "a changed order is not reported", "IBKR gave order ID ... to order ... while order ..., journalled under it, has not ended", or "before showing it, and this adapter did not send it" | IBKR shows one of the engine's orders with another side, quantity or limit than was recorded, gave its number to another order, or reports an order under this client ID that the adapter did not send | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** No command settles it. Look at the orders in IBKR, cancel what should not be there, and reconcile before starting again ([paper trading](paper-trading.md), "What can go wrong") |
| "has waited ... for IBKR's commission report" | A trade happened but cannot be recorded without its commission | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check the trade at IBKR, then reconcile before starting again |
| "has not replayed that execution" | A cancellation held for a trade's commission, and IBKR did not repeat that trade after a restart | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check the order and its trades at IBKR, then reconcile. Leave the `.held` file alone |
| "order ... of client ... reported status ..." (`UnrecognisedOrderReport`) | IBKR gave an order a status this adapter does not know. It is not guessed at and not recorded | A fault: leave the adapter stopped, look at the order in IBKR, and tell the developer with the stop message |
| A report it cannot state exactly (part shares, a zero or odd price, a commission in another currency) | It will not record an approximation | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** A fault: investigate before starting again |
| "the stream file ... is refused" | A market-data file is not as the data job writes it, is another run's, or is older than one already delivered; nothing from it was sent | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Boost: leave the adapter stopped and follow the Boost steps in [market data](market-data.md), "What happens to the file": stop `ti-data.timer`, wait until `ti-data.service` is not running, move the file aside (never edit it), `sudo systemctl start ti-data.service`, start `ti-data.timer` again, then start the adapter. The Traditional IRA: do not move the file yet, and leave the adapter stopped. Follow the numbered steps in [market data](market-data.md), "What happens to the file": stop `ti-data@trad-ira.timer`, wait until `ti-data@trad-ira.service` is not running, read `manifest.json` once, then either leave the file alone and get help (listed, or no manifest; for a listed file the ways out are a fresh run with its own warm-up, or the exact published bytes from a copy if the file was changed) or move it, run the job, check it worked and start the adapter. Either way, start the timer again at the end |
| "the run's stream folder ... does not exist" | The data job has not written this run's warm-up (after a crash resume: the first run's log is missing) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Run the warm-up, then start the adapter. If the log already holds committed delivered inputs, the adapter says so instead ("the log <path> already holds N committed delivered inputs beyond its configuration"): it is a crash resume, so restore the first run's log and do not run a warm-up ([market data](market-data.md), "A crash resume") |
| "already holds N committed delivered inputs beyond its configuration" | The log is a crash resume's (it holds copied history a fresh run's cannot; N counts delivered inputs only, market data and the adapter's broker snapshots, never operator, approval or configuration inputs), and the first run's log is not in the engine's folder, so the run's stream folder cannot be found. A stream folder with no log beside it, named in the message, is likely the first run's | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Restore the first run's log, unchanged, from the backup and start again. Do not run a warm-up under the new name ([market data](market-data.md), "A crash resume") |
| "has more than one stream folder" | Two stream folders belong to the run, the one named after the running `TI_RUN` included (a warm-up run for a resumed `TI_RUN` while the first run's log was missing) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Move the extra folder out of `streams/boost/`, keep it, start the adapter |
| "nothing shows it is that run's crash resume" | The run shares the identity of the run whose folder it found but is not shown to be its resume. One of three cases: a dry-run first run started again without an approval (a paper engine refuses such a start itself); a resume of a first run that crashed having committed only its configuration; or a log that is not a copy of that run's records, record hash for record hash (one repeating its input IDs with other content, say) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** For the first two, start a fresh run with its own warm-up (a dry run needs no approval; a paper run needs its approval); for the third, resume the crashed run's own log with `engine -resume` ([market data](market-data.md), "A crash resume") |
| "names this run in its first records but cannot be read" | The log beside a stream folder starts as this run's but cannot be read further (damaged) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** The message says "Nothing is delivered: restore that log as the engine wrote it"; do not restore a server snapshot for it (the only backup rolls back both accounts): keep the log exactly as it is, stop every data timer and bring it to the owner; never edit it ([market data](market-data.md), "A crash resume") |
| "does not follow its record hash chain" | A log compared to find the run's stream folder states record hashes its records do not give: it was changed after the engine wrote it | The message says "Restore it from the backup as the engine wrote it; never edit it". Do not follow the "from the backup" part: do not restore a server snapshot for it (the only backup rolls back both accounts). Keep the log exactly as it is, stop every data timer and bring it to the owner; never edit it ([market data](market-data.md), "A crash resume") |
| "cannot be matched to any run" (the adapter stops) | A log beside a stream folder cannot be read from its first records (whether or not a folder of the run's own name exists): it may be this resumed run's own first log, damaged | Keep the logs and folders exactly as they are, stop every data timer and bring it to the owner, who decides; never restore a server snapshot for it. After a crash resume the owner finds the first run's log as the engine wrote it; never run a warm-up for the new name. Only if the log is an old run's and its run has ended does the owner move the folder out of `streams/boost/` and its log out of the engine's log folder (beside the running log), keeping both as evidence in a folder outside both ([market data](market-data.md), "A crash resume") |
| A warning: "stream folder ... skipped: its log's first records cannot be read, so it cannot be matched to any run" | The warning that comes with the stop in the row above | As that row |
| "the delivery record ... cannot be read" or a permission error reading `.delivered` | The delivery record is malformed or inaccessible. With streams enabled, the adapter reads it as it comes up, before it checks for orders a pending input may have released | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If an input may be pending, check IBKR's open orders, executions and order history first, even without a warning. Leave the adapter stopped, keep the files intact and ask the owner or developer for help. If it is a permission error, have the developer fix the file's owner or mode without changing its content. Never edit the record or restore a [server snapshot](server.md#backups) for it. That would roll back both accounts. |
| "the staged batch ... cannot be read" | This run's unfinished `.delivered.staged` file is missing, unreadable at startup or differs in checksum or length from the `.delivered` record; or one of its lines is not a whole outbox entry of this batch's run ("is not an outbox entry", including a stream entry whose two copies differ, or that names no run or another run), holds a number the adapter never writes (`NaN`, `Infinity`, or one too large for a float), states a number whose digits are not all zero but which reads as zero ("states the number 1e-400, which reads as zero"), states a field twice in one object, has an envelope stating two names that differ only in case, names an input an earlier line names, or "disagrees with the outbox copy of" the same input (the message names the outbox file too: check both). Nothing is struck off the outbox or queued from it. At startup the adapter stops before sending even the part already in the outbox. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check IBKR first for any orders named. Leave the adapter stopped and involve the developer to restore both files together from backup. Never edit either ([market data](market-data.md), "What can go wrong") |
| "Saved inputs refused at start" (`OutboxInvalid`) | At startup, before any batch is resumed or a pending input asked for again, a saved input (in the pending file, the outbox or the part of the `.delivered.staged` file this run could resume) breaks a rule a stream line is held to: the field-name rule, or, for a session close, the close rule. Each line of the message gives the rule it breaks. Any saved input's own field names and its envelope's are held to the rule, whatever its type; its nested fields are held to it only for a data-job input. A pending margin reading, broker snapshot, account snapshot or reconciliation is read earlier, by the pending reader of "Saved margin readings refused at start" below, and one that breaks the reader's rules stops there, before this check runs: the message opens with the pending file and "states the field ... twice in one object" for a field stated twice exactly anywhere in it, or, when its figures pass, "states ... more than once under the engine's case-insensitive match" for two names in one object, at any depth, that differ only in case, or "states the number ... that the adapter cannot hold exactly" for a number stated more exactly than a float holds; the released-orders line and the do-not-edit list follow. The rule: a field stated twice, whether exactly alike (`close` twice, or `close` and its escaped spelling `\u0063lose`) or under the engine's case-insensitive match (`close` and `CLOSE`), a broken escape, or a character too new for the adapter's Python. Every field the input states is read, so an exact repeat a plain JSON reader would drop is refused, and the input's type is read case-insensitively, as the engine reads it (`TYPE` counts as the type; `type` beside `Type` is itself refused). A pending input, or an outbox or staged entry's envelope, stating its type only in another case stops first, at "Saved margin readings refused at start" below, as one that cannot be classified. The engine would keep the last copy, so it could read a price other than the one the adapter marks. The close rule is the stream reader's own: a saved input typed `market.session.closed` must be schema version 1 (the whole number, not `true` or `1.0`), with an event time that is an RFC 3339 time with its zone and a payload of exactly `period_end` and `instrument_ids`. Its `period_end` must be its New York session's NYSE close (early closes included) and its event time that same instant (ADR 0021), and its instrument IDs a non-empty list in strictly ascending order. A pending input is judged on its own type and payload, whatever else it carries (a nested `envelope` field included); an outbox or staged entry is judged on its envelope, or on its own fields when it has none. A close that breaks it would set the engine's day at the wrong instant. The refusal names the close and the reason in the stream reader's words (any instrument IDs it quotes shown as below), for example "closes session 2027-11-26 at 2027-11-26T21:00:00Z, which is not that session's NYSE close 2027-11-26T18:00:00Z". A close already in the engine's log is refused too: whether its day is right is a person's call. The data job never writes one, so an earlier build or a hand edit saved it. Each line names the location, the input's ID and the field or the reason, each shown as in the margin stops (quoted, account numbers masked, control characters escaped, cut to 64 characters); nothing is resumed, rewritten or sent. With a pending file there, the message's last line says the pending input may already have released orders, before the list of files not to edit (the pending file, `.outbox`, `.handover`, `.handover.decisions`, `.run-ended` and the delivery files) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check IBKR first for any orders a pending input may have released. Leave the adapter stopped, keep every named file intact and give the message to the developer. Restarting repeats the check ([market data](market-data.md), "What can go wrong") |
| "Saved margin readings refused while running" (`WhileRunningRefused`, a kind of `OutboxInvalid`; the stop line reads `adapter stopped: WhileRunningRefused: ...`) | A saved input failed the margin check ("The margin ratio" above). The adapter checks the pending input and outbox before cleanup, retry or sending at the top of a turn. It also checks each part read from the staged file just before the outbox write. A staged refusal names the absolute line number, starting at 1, and leaves the whole part unqueued. The files stay as they were at that check, including any changes earlier in the turn. Possible causes include an unsafe ratio, a reading or figure that cannot be judged, a pending input that cannot be classified (no usable ID, no text event type, no object payload), an outbox entry that cannot be classified as at start, an input whose type, ID and recorded content disagree about being one of the extra full snapshot's two inputs ("The margin ratio" above), a margin reading in a staged part or in an outbox entry with a run tag or stream envelope ("a margin reading is never part of a stream batch"), a broker snapshot whose unreadable list the engine would refuse, or a pending file that is not an input object. A pending file or outbox that cannot be read stops with the reader's own error, naming the file, except that invalid UTF-8 in the pending file, either reader's `OutboxInvalid` and errors that cannot carry the stop message in their own type become `WhileRunningRefused`. Pending JSON syntax errors and OS errors keep their types. For all these read failures the last line begins "Saved margin readings could not be read while running". Each line names the location, the input's ID (or "no usable ID") and the reason. The ID is shown in quotes, with account numbers masked as `<account>`, line breaks and other control characters escaped (a line break shows as `\n`), and cut to 64 characters, so a damaged ID cannot split a refusal over two lines, hide its reason or show an account number. A zero is not refused while running. With a pending file there, the message's last line says the pending input may already have released orders, before the do-not-edit list. Public pages omit the journal reason and private pages keep at most 300 characters of it. Read the unit journal for the full message | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If the message says a pending input was waiting, check IBKR's open orders, executions and order history for orders it may have released first. Leave the adapter stopped, keep all named files intact and give the message to the developer. On restart, the margin check reports "Saved margin readings refused at start" for refused content it reads again. Only the same run checks its unfinished staged batch. A read failure can stop it earlier. Torn pending JSON keeps the decoder's message with the order warning and file list. A plain `ValueError` from the pending reader (such as an integer over Python's digit limit) can stop startup without those lines |
| "Saved margin readings refused at start" (`OutboxInvalid`) | The message gives each refused input's ID or position, location, reason and what the current engine log shows. A staged copy that differs from the outbox copy under its ID, or either of whose saved texts states a number more exactly than the float it reads as, is refused as "cannot be judged: its copies disagree", and nothing is resumed or struck. If the saved copies disagree or a number loses precision when read (`0.0049999999999999999999` becomes `0.005`), the message says "could not be judged against the engine log". If the log shows more than one commit under that ID, the message says "committed more than once" even when the adapter cannot compare the content. For a pending input with multiple commits, check IBKR for any order it released. The comparison distinguishes types, so `false` and `0` are "other content". Each ID, in the refusal lines and in the line about the pending input's released orders, is shown as while running: quoted, masked, escaped and cut to 64 characters. So is an ID that line quotes from why the earlier run could not be identified (a pending input with no readable `recorded_at`) or why the engine log could not be read (a broker snapshot or reconciliation the engine refused or counted and then failed on). A pending file that is not a JSON object (JSON `null` included), and a staged entry whose envelope is not an object, are refused as "cannot be judged", as are a pending input that cannot be classified (no usable ID, no text event type, no object payload), an outbox or staged entry that cannot be classified (no text type under its envelope's exact `type` field, or its own `event_type` without an envelope; no object payload), an input whose type, ID and recorded content disagree about being one of the extra full snapshot's two inputs ("The margin ratio" above), a margin reading in a stream batch (staged, or an outbox copy with a run tag or a stream envelope: "a margin reading is never part of a stream batch"; nothing is resumed or struck) and a broker snapshot whose unreadable list the engine would refuse. It checks for orders released for the pending input even if another input caused the stop. If the pending file has changed or the adapter cannot verify a single pending ID, the message asks you to check IBKR for any order the input released. For a verified pending ID, the adapter reads the log twice. It compares the header's configuration hash and strategy version, the committed group count and the next sequence. It also compares committed input IDs, types, schema versions, sequences, payloads and marks, along with release payloads. The comparison excludes envelope timestamps, sources, correlation and causation IDs, and release envelope metadata. A mismatch or a broken record hash chain prevents it from listing orders. So does a release for the input that it cannot read (no object payload, a `send` that is not `true` or `false`, or an order to send with no text client order ID), even beside readable ones: the message says "its log holds a release the adapter cannot read" and asks you to check IBKR for any order the input released, never "released no orders". If it already found the input committed in an earlier run, that log must still show the input and every order it identified as unsent for that input. The message distinguishes an earlier run it could not identify from a named run whose log it could not read. If the pending input is "absent from the engine log on the first read" and no earlier run confirms a commit, the adapter checks the current log again. It reports "was not found committed" if the input is still absent, "commitment changed during the check" if the commit now appears, or "commitment could not be rechecked" if the log cannot be read or verified. In each case it asks you to check IBKR for any order the input released. An unmarked order or one cleared for resending may already be at IBKR | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** **Check IBKR for those orders first.** Leave the adapter stopped, keep all named files intact and give the message to the developer. Restarting repeats the check. No `relay.py resolve` option clears a refused margin reading or account snapshot |
| "states the number ..., which reads as zero" or "element N's envelope states ... more than once under the engine's case-insensitive match", naming the pending file or `.outbox` | A saved number whose digits are not all zero reads as zero (`1e-400`, `-1e-400`), in any field of any entry, or a market-data entry's saved envelope states two names that differ only in case (`Type` beside `type`). The pending or outbox reader refuses the file before anything judges it, so the stop is never a zero rule or a placeholder passed ("The margin ratio" above). At startup the message opens with the reader's refusal, naming the file and the number (a longer one is cut to 40 characters, then marked with "…" and its full length, so a cut never reads as a stated zero), then the released-orders line (for an unreadable pending input it ends "check IBKR for any order this input released.") and the do-not-edit list. While running it stops as `WhileRunningRefused`, "Saved margin readings could not be read while running", with the check-IBKR line when a pending file is there. Nothing is struck, moved, sent or rewritten | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check IBKR first for any orders a pending input may have released. Leave the adapter stopped, keep every named file intact and give the message to the developer. Restarting stops the same way on the same files; `resolve --run-ended` and `settle-ended-run` refuse them too |
| The adapter stops (at startup or while running) or `resolve --run-ended` refuses, naming `.run-ended` and an outbox ID, "different inputs" or "adds no outbox entry" | Before resuming delivery, the adapter checks every settlement. An outbox ID may appear only once across all outbox lists and cannot also name a settled input. Copies of an input must match, including each value's type. A later line for the same input and run must add an outbox entry or name a set-aside text new to that input. The stop names the line or both lines, counting blank lines. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Leave the adapter stopped and the files intact. Check IBKR's open orders, executions and order history and give the developer the message. See [re-delivery](redelivery.md#who-runs-the-commands). |
| `resolve --run-ended` refuses with "not an input object" or "cannot be read as JSON", naming the pending file, or "has a type that is not a string", or with "this command changed nothing: ... too deeply nested to encode or read" | The pending file is there but holds no input object (`null`, an array, a string, a number, `true` or `false`), or the command cannot read it as JSON (cut short, not JSON, a number with more digits than Python reads, or arrays nested too deeply) at its first read or at either check before it writes; or the pending input's `type` is not a string; or the settlement it built cannot be written or read back because a value in it is nested too deeply. The command checks the pending input, each entry from the initial outbox read and each quoted set-aside text for nesting beyond 64 levels, and each saved `.run-ended` line for nesting beyond 66 levels. It names the file and the line or element with "nests values more than … levels deep" or "names a set-aside text nested more than 64 levels deep". If nesting prevents the initial read, it names `.outbox` with "cannot be read as JSON". A notice it cannot format, encode as UTF-8 or as either output stream's encoding, or print because stdout or stderr is missing, closed or takes no text, refuses with "cannot be shown". The depth check excludes the existing `.outbox.set-aside` file and the locked reread when striking entries. Only a missing pending file counts as an input already settled. These initial checks run before anything is set aside, recorded, struck or removed | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Leave the adapter stopped and the files intact. Check IBKR's open orders, executions and order history and give the developer the message. See [re-delivery](redelivery.md#who-runs-the-commands). |
| `resolve` (all decisions and `--run-ended`), `retire` or `settle-ended-run` refuses, naming `.run` with "is not a regular file", "the run record ... changed", "names an empty run", "not a run's identifier", "not a log file name in its directory" or "too deeply nested to read as JSON", or `resolve --run-ended` says `.run` "names a different run than log" | Under the pending lock the command refuses a symbolic link (even a dangling one), a named pipe or a folder without opening it. The message specifies "(a link)", "(a FIFO)" or "(a folder)". If a FIFO replaces the file before open, the command refuses without waiting or reading. A different device or inode gives "changed". Only a FIFO that reuses the same inode on the same device gives "is not a regular file (a FIFO or a device?)". The command also refuses a record nested too deeply to read, an empty run ID or one with leading or trailing whitespace. The `log` field must be a bare file name. The command refuses an empty name, `.`, `..` or a name containing `/` or a NUL byte. These checks apply even when `settle-ended-run` finds no input waiting. Before settling, `resolve --run-ended` also refuses if `.run` names a log the command inspects and the waiting input's run ID disagrees with that log. The logs it inspects are the fresh log, each earlier log it searches and the one that stops the search; a named log outside that search is not read. No record changes and nothing is queued or struck off. The command may create an empty `PENDING_FILE.lock` first. Never remove it. A genuinely missing `.run` for a waiting input gives "has no record of the run it was sent to" with `resolve --run-ended` and "was not sent to the run" with `settle-ended-run` | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Leave the adapter stopped and the files intact. Check IBKR's open orders, executions and order history and give the developer the message. See [re-delivery](redelivery.md#who-runs-the-commands). |
| "is not JSON", "is not ... as ... writes one", "is not a list of inputs as the adapter records them", "names one input twice", "states the field ... twice in one object", "is not a record of the run an input was sent to", "is not a list of held reports" or "changed while it was read", naming another of the adapter's files: the pending file, `.handover`, `.handover.decisions`, `.run`, `.run-ended`, `.not-handed-over`, `.corrections`, `.late-fills`, `.outbox`, `.outbox.set-aside` or `.held` | The file holds something the adapter did not write. A pending file that is not UTF-8 is refused as "pending <path> is not JSON", followed by "pending input could not be read to check released orders" (no released order was checked, so check IBKR) and the list of files not to edit. A pending file that is UTF-8 but not JSON stops with the JSON reader's own message (such as "Expecting value"), with the same lines after it. “States the field ... twice in one object” means a field such as an open order’s `client_order_id` occurs twice, even if the values agree. The message quotes the name, masks account numbers (only a client order ID of the engine's own form, `tw-` and 24 hex digits, is shown whole; any other name, a `tw-` one included, is masked) and limits the displayed name to 64 characters. Before resuming delivery or retrying a pending input, the adapter checks `.outbox`, `.handover`, `.handover.decisions` and `.run-ended` (including any set-aside texts in its lines). A repeat stops it before cleanup or sending. Startup stops before cleanup or replay if the pending file changes between reads or a pending margin reading, broker snapshot, account snapshot or reconciliation repeats a field ("The margin ratio" above). At startup the adapter also reads a pending **fill** strictly, including its nested fields. A repeat stops the start before delivery resumes or the fill is replayed. The message names the pending file, quotes the field and shows the input ID with account numbers masked, and says to check the fill against IBKR before starting. The file stays byte for byte as it was. The owner commands `relay.py resolve`, `retire` and `settle-ended-run` read the pending file strictly as well. `acknowledge-late-fill` reads it just as strictly, but only when the engine log does not already show that the order ended. If any of these commands finds a repeated field at any depth, the command refuses before recording or striking anything. This applies to every input type. For a repeat found just before `resolve --run-ended` removes the pending file, see [Who runs the commands](redelivery.md#who-runs-the-commands). The adapter's own start read does not cover other pending inputs or the `.run`, `.not-handed-over`, `.corrections`, `.late-fills`, `.refused` and `.never-sent` records. The earlier "Saved inputs refused at start" check above covers every pending input's own and envelope field names and a pending market-data input's nested ones. Only a settlement that needs to set entries aside reads the separate `.outbox.set-aside` file. A command that encounters a repeat refuses. During a run, the delivery warning lists an unreadable outbox as waiting, and the order-due check counts unreadable evidence as an order due. A repeat on a send or cleanup read ends the run. The failing read sends, strikes, sets aside and rewrites nothing. Earlier exchanges, hand-overs and recorded broker evidence stand. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Never edit or delete it to get past the stop, and never put back an old `.outbox`: it would lose inputs recorded since. For `.handover`, `.handover.decisions` and `.run-ended`, follow [re-delivery](redelivery.md), "What can go wrong". For the others, leave the adapter stopped, check IBKR's open orders and today's trades, and tell the developer |
| IBKR error 326 | At startup, or after the 30-second grace following its own session close, another program holds this engine's client ID; the adapter stops and never picks another | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Stop the other program. A transient 326 after its own close is retried as described under "Scheduled interruptions" |
| "mode 'live' is disabled until the limited-live gate" (`LiveSendingDisabled`) | The adapter's configuration says `"mode": "live"`. It stops at start, before it contacts the engine or IBKR; nothing is sent. The engine refuses `-mode live` too. This message comes only when the account is not a paper one | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Changing the mode alone is not enough for paper: the account number must be the paper one (beginning `DU`) as well. Set `"mode"` to the engine's mode: `"paper"` with the paper account, or `"dry-run"` with `"paper_sending_enabled": false`. Then start the adapter |
| "refused: the configuration ... is refused:", then "mode live names account '<account>', but an account ID beginning 'DU' is a paper account", "mode paper names account '<account>', but an IBKR paper account ID begins 'DU'" or "paper_sending_enabled is set on a live configuration; only paper sends" ("on a dry-run configuration" in dry-run) | The mode, the account and the sending switch do not fit together. Nothing is contacted or sent. `<account>` is printed in place of the number | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** The first: set `"mode"` back to the engine's mode. The second: put the paper account's number back. The third: set the mode back to `"paper"` with the paper account, or switch `"paper_sending_enabled"` off for a dry-run. Then start the adapter |
| "no order the engine released explains" or "IBKR shows N unexplained open order(s) or execution(s)" | At start or after a reconnect IBKR shows an open order or a trade of today that no run of this engine released: one placed by hand or by another program, or by an earlier run no longer read. The link is not treated as matched; nothing is sent | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Look at each in IBKR (the message lists them by order reference, client ID and order number). Cancel each unexplained open order that should not be there; reconcile each unexplained execution, which cannot be cancelled ([reconciliation](../runbooks/reconciliation.md), "Find the cause"). Reconcile before starting again ([paper trading](paper-trading.md), "What can go wrong") |
| "IBKR names no account on an open order: order N of client C ..." or "IBKR names no account on execution '...' of order N of client C ..." (`AccountNotNamed`) | IBKR reported an open order or a trade without saying whose it is, at a start, at a reconnect or while the adapter ran. Nothing more is sent and the order or trade is not recorded. The message gives the order number, client ID, perm ID, order reference and, for a trade, the execution ID; never an account number | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** See "IBKR reports an open order or a trade that names no account" under "What can go wrong" below |
| "could not be read in full" | IBKR did not answer every part of the account read at start or after a reconnect, and either an order is due (then after three reads in a row, the message saying "an order is due" and why) or what is missing is not positions or cash. With no order due, missing positions or cash make the adapter wait instead of stopping (see "A reading of positions or cash that stays incomplete" below) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check IB Gateway is logged in, then start the adapter again |
| "the link to IB Gateway was dropped during 3 reconciles in a row", "did not agree in 4 account reads", or open-order reads that disagree (`ReconcileIncomplete`, "the link is not reconciled and nothing is sent") | The link kept dropping, or IBKR's orders kept changing, while the adapter matched them | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** See "The link to IB Gateway drops" under "What can go wrong" below |
| "the reconciliation owed after the start or reconnect was cut off: ... an order is due (...), so the read was tried 3 times in a row" | The link was made again and matched each time, but in three readings in a row for the reconciliation sent to the engine, IBKR did not give everything (the last one was cut off), with an order due each time. The message says what was not finished and why an order is due; "IBKR's open orders in the account read were not read" means the open-order list itself was not finished or the link went, so the adapter cannot tell and counts it as due. No reconciliation and no stream input is sent | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check IBKR for the account's open orders, and that IB Gateway is logged in and keeps its link (`docs/runbooks/gateway-login.md`), then start the adapter again |
| "the reconciliation owed after the start or reconnect could not be read (...)" with "an order is due", or "the account could not be read in full for the broker snapshot in 4 attempts over N seconds" | For the first message: the positions or the cash were missing from three readings in a row for the reconciliation, with an order due each time. With no order due the adapter waits instead of stopping (see "A reading of positions or cash that stays incomplete" below). For the second: IBKR did not give the whole account for the day's snapshot in four reads, with waits of 5, 15 and 30 seconds between them. Either way no stream input is sent. N is the time the four reads actually took: the 50 seconds of waits plus each request's own time, up to its timeout. The message ends with what became of the last download of the account values ("the last account values errored: IBKR code 2100: ...", "did not end within 10s", "ended; ExcessLiquidity missing", or "ended; excess-liquidity unreadable: its ratio to net liquidation is not finite" when IBKR's net liquidation is a positive figure too small for Excess Liquidity to be divided by it; see "The margin ratio" above) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** See "The balances could not be read" under "What can go wrong" below, then start the adapter again; the file is delivered then ([market data](market-data.md), "What happens to the file") |
| "outbox ... differs from .run-ended, kept unsent" | The chosen ordinary or batch entry differs from the settled input under its ID, or a stream copy fails the [comparison](redelivery.md#what-it-does). The adapter keeps the entry queued without recording or sending it. Earlier work in the same drain stands. Choosing that entry again repeats the stop. When the message ends with "Outbox cleanup stopped", startup or per-turn cleanup found a margin reading or urgent reconciliation or snapshot differing from `.run-ended`, before reading the engine log, and dropped none of the entries it judged. Even identical data can stop a fresh warm-up (see the next row). A corrected close, different instruments or a warm-up start that changes the adjustment base stops delivery. So does an encoder change that alters the payload bytes and their hash, even for equal decoded data. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| "outbox ... settled data absent from run log, kept unsent" or "breaks its record hash chain" while checking a settled stream input | This run’s log lacks the ID or its record hash chain failed verification on the ID lookup or the full read. The chosen entry is neither struck nor sent. Earlier work in the same drain stands. Choosing it again repeats the stop. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| "outbox ... settled data in unverified batch, kept unsent" | The batch holds a settled stream input. The adapter lacks `--streams` or the latest batch in `.delivered` cannot confirm the earlier run and its drop. The whole batch stays queued. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| "outbox ... is no market-data copy, kept unsent" | The chosen stream entry and the settled input under its ID do not both name `marketdata` and the same supported type and schema version. The entry stays queued and unsent. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| "outbox ... fails its payload hash, kept unsent" | The queued stream envelope repeats a settled input ID, but its payload cannot be encoded or its own hash is missing, malformed or wrong. The adapter stops before removing or sending the entry. If it was checking an earlier run's batch, the whole batch stays queued. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| "outbox ... differs from .run-ended (listed), kept unsent" | The chosen entry differs from the copy listed under its ID in a settlement's outbox. The adapter keeps it queued and stops before recording or sending it. Earlier work in the same drain stands ([re-delivery](redelivery.md#what-can-go-wrong-and-what-the-program-does-then)). When the message ends with "Outbox cleanup stopped", cleanup found the conflict before reading the engine log and dropped none of the entries it judged. | If the message says a pending input was waiting, **check IBKR's open orders, executions and order history first.** Leave the adapter stopped. Do not edit the files it names or run `resolve --run-ended` again. Give the message to the developer. |
| "input ... is in .run-ended: replay stopped." | The pending input awaits the current run's reply, but a settlement names its ID as the settled input or a listed outbox entry. No supported restart produces this conflict. A hand edit or a file copied back can cause it. The adapter stops before replaying that input. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** **Check IBKR's open orders, executions and order history first.** The input may already have released orders. Leave the adapter stopped, edit none of the files and give the message to the developer. Do not run `resolve --run-ended`. It refuses an input of the current run. |
| "pending input ID must be nonempty UTF-8 text" or "ID in .run-ended is not valid UTF-8 text" | The adapter cannot safely compare the pending ID with the settled input and outbox IDs. The [replay check](redelivery.md#what-can-go-wrong-and-what-the-program-does-then) leaves the input pending and sends or removes nothing. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** **Check IBKR's open orders, executions and order history first.** Leave the adapter stopped, edit none of the files and give the message to the developer. |
| "Outbox cleanup stopped" | The last line of every startup or per-turn cleanup stop, the line a failed-unit page shows. It opens with the check-IBKR warning when a pending input is there, so a long reason cannot push the warning off the page. The preceding journal line gives the reason. If cleanup cannot take the outbox lock, the preceding line keeps the `OutboxLockError` with the lock path and failed step. That cleanup removed no entries. Follow the “outbox lock” row above. When cleanup's verified read of the engine log fails (the log cannot be read, or its record hash chain breaks), the stop keeps the log reader's `ResolveRefused` message and adds this same last line. When cleanup's read of `.run-ended` fails, the stop keeps the reader's `HandoverRecordInvalid` message for a malformed line, or says the file "could not be read", and adds this same last line too. A pending input with no usable ID, and an outbox entry whose extra-full-snapshot identity cannot be judged, also stop with it. So do an entry cleanup would drop that `.run-ended` names with other content ("differs from .run-ended" rows above) and an ID in `.run-ended` the engine would read changed; cleanup then drops none of the entries it judged. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If the line says a pending input was waiting, check IBKR's open orders, executions and order history first. Read the line before it in `journalctl -u ti-adapter-boost` (an IRA's: `journalctl -u ti-adapter@trad-ira`) and follow that row. Leave the adapter stopped and keep the files unchanged. |
| "an outbox ID or the pending input ID is not valid UTF-8 text, kept unsent" | The engine would read a queued ID differently. On a later turn this check also covers the pending ID. Cleanup stops before reading the log or removing any entries. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If an input was pending, check IBKR's open orders, executions and order history first. Leave the adapter stopped, keep the files unchanged and give the developer the message. |
| "a pending input file may be present" | Startup found a queued margin reading, urgent reconciliation or urgent snapshot and could not confirm that the pending file was absent. Even a matching pending input stops cleanup. The outbox stays intact and replay has not begun. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Check IBKR's open orders, executions and order history first. Leave the adapter stopped. Give the developer the message and leave all files intact. |
| "outbox margin reading ... uses a reserved retirement ID", "carries a run tag" or "carries a stream envelope" | At startup or on a later turn, a margin reading has an ID reserved for order retirement or carries batch or stream fields. The adapter only writes ordinary margin readings. Cleanup stops before reading the log or removing any entries. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If an input was pending, check IBKR's open orders, executions and order history first. Leave the adapter stopped, keep the files unchanged and give the developer the message. |
| "outbox cleanup failed" | The adapter could not complete the single outbox write. A failure before replacement leaves the old file intact. A failure afterwards can leave the entire removal in place, so the message lists every entry it may have dropped, by kind, as committed or unsent. While the alarm is urgent, an unsent snapshot there means the sale is still waiting. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Leave the adapter stopped. If an input was pending, check IBKR first. Keep the outbox and any temporary file and give the developer the error. |
| "outbox ID or an ID in .run-ended is not valid UTF-8 text, kept unsent" | The engine would read the next outbox ID or an input or outbox ID in `.run-ended` differently. Even with no input pending, the adapter stops before it sends or removes the chosen entry. Earlier work in the same drain still stands. When the message ends with "Outbox cleanup stopped", cleanup found it before reading the engine log and dropped nothing. | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If the message says a pending input was waiting, **check IBKR's open orders, executions and order history first.** Leave the adapter stopped, edit none of the files it names and give the message to the developer. |
| "line N of .run-ended already settles input …" | A status report or fill still waits after its settlement was recorded. Startup gives this message for an earlier run. `resolve --run-ended` refuses a repeat for any run, changing nothing. | While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply. Stop for a person. Keep the adapter stopped and the files intact for [manual reconciliation](redelivery.md#an-interrupted-report-settlement). |
| "awaits its reply from an earlier engine run" | The adapter stopped while it waited for the engine's answer to an input, and the engine now running is a fresh run, not that run resumed | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Resume the crashed run, or cancel at IBKR what the message names and any order the earlier run sent that is still open, confirm each cancelled, then with the adapter stopped settle with `resolve --run-ended ... --journal ENGINE_LOG --reason "..."` ([paper trading](paper-trading.md), "What can go wrong"). If the command refuses the waiting input's own outbox copy, keep the adapter stopped and the files intact. Check the copy against the pending input and the engine's logs ([re-delivery](redelivery.md#who-runs-the-commands)). |
| "carries other content than the input the engine committed", or "has no ... that can be read" naming a report | An input or report in the adapter's files is not as the adapter records it; it is neither sent nor dropped | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Never edit the files; investigate against IBKR before starting again |
| "gave up after N attempts", "no handshake within connect_timeout", "Gateway closed the connection during the handshake" | The adapter could not connect to IB Gateway after its growing pauses (`max_connect_attempts`) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** `docs/runbooks/gateway-login.md`, then start the adapter |
| "holds a risk.order.released decision ... the adapter cannot read", "is not a JSON object", "must have a non-empty text type" or "carries no decisions list" (`EngineUnavailable`) | A release in the engine's reply is at a schema version this adapter does not read, its version and quantity scale disagree, its `send` is not true or false, or it is to be sent without a client order ID in text. The same refusal applies if the reply lacks a list of decisions or any decision is not an object with a non-empty text `type`. The whole reply is refused before any of its orders reaches IBKR, the readable ones too, and the input stays awaiting its reply, so every start stops at it again | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Leave the adapter stopped and the engine's log and the pending file unchanged, and tell the developer with the stop message: the engine and the adapter are most likely not builds of the same release. Never retire an order or edit a file to get past it |
| "cannot connect to the engine's socket", "cannot read the engine's durable log", "EngineUnavailable" or "the engine refused the input" | The engine is not running, has not finished starting (a fresh run records your Run approval before it listens), has stopped, or refused an input. Nothing is sent and the input stays where it is | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If the log holds an invalid refusal mark, or any mark on a broker snapshot or reconciliation (a [refusal](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation), or a valid version 2 processing failure, where the engine counted it and then failed), stop for a person: keep both stopped and the log and the adapter's pending input unchanged; there is no built route on from that log yet. Any other valid version 2 processing failure (the engine counted the input, then failed), on an order report, a clearance or any other input, and any input marked more than once, is not resumable either (a processing failure's message shows the input's ID quoted, masked, escaped and cut to 64 characters, then the engine's reason as it recorded it): `-resume` refuses the log, so leave the log and the adapter's pending input unchanged, check every open order at IBKR, open an issue, and start no run from that log until the cause is found ([the engine](engine.md), "A report counted before the engine failed" and "A report marked more than once"; [restart](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation)). Otherwise, start or resume the engine ([the durable log runbook](../runbooks/durable-log.md), "Restarting an engine"), then start the adapter. If the message names an earlier run's log, that log is missing or unreadable: restore it. A refusal is a fault: investigate |
| "holds its Run approval ... not as its second record straight after its configuration" | A log in the chain of runs (this run's or an earlier one's) holds its Run approval somewhere other than straight after its configuration. The engine applies only the approval it records there, so it never applied this one, and it names no earlier run (ADR 0027, amended 2026-10-17). The adapter does not open the log it names. At a start the adapter stops before it sends anything. The same refusal in the check of fills since the close withholds that session's reading. The Flex reader walks the whole chain to the first run, so it refuses every reading (it writes nothing to the cash ledger) while such a log is anywhere in the chain, even when the adapter itself starts | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Keep the log unchanged, do not restore or move the log it names, and stop for a person: follow [Investigating a Boost approval](restart.md#investigating-a-boost-approval) (for an IRA, [Resuming after a crash](restart.md#resuming-after-a-crash)). Restarting does not clear it |
| "the engine's durable log ... cannot be read at line ...", or "final record hash" | A log the adapter reads (this run's or an earlier one's) is damaged, was changed, holds a report at a version this build does not read, or is not the log the Run approval named. It also stops on a number the engine would not write, such as a cash amount too small to hold or one whose cents would change when read; the message names the record's input and the number ([A number the engine would not write](#a-number-the-engine-would-not-write)). Nothing is sent | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Never edit a log. Follow [the durable log runbook](../runbooks/durable-log.md); for an unknown version, [order lifecycle](order-lifecycle.md). Restarting the engine does not clear it |
| "InputTooLarge", "above the 1048576-byte frame limit" | The adapter built an input larger than the link to the engine carries. It was not sent, the engine has decided nothing on it, and it stays where it is, so every start stops at it again | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** A fault in the adapter: starting again cannot clear it, and restarting the engine does not help. Leave the adapter stopped, delete or edit nothing, and tell the developer, with the stop message. If the engine now running is a fresh run, the adapter stops with "awaits its reply from an earlier engine run" instead: follow that row, and still tell the developer, since the fault that built the input remains |
| "InputNotEncodable", "cannot be written as JSON" | The adapter built an input a message to the engine cannot carry, for example one holding a number that is not a real one (NaN or an infinity). It was not sent, the engine has decided nothing on it, and it stays in the pending file, so every start stops at it again | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** A fault in the adapter: starting again cannot clear it, and restarting the engine does not help. Leave the adapter stopped, delete or edit nothing, and tell the developer, with the stop message. If the engine now running is a fresh run, the adapter stops with "awaits its reply from an earlier engine run" instead: follow that row, and still tell the developer, since the fault that built the input remains |
| "FileNotEncodable", "cannot encode <file>: it holds or would hold NaN or an infinity" | The adapter refused to write a number that is not a real one (NaN or an infinity) to one of its own files. The message names the file (the outbox, the pending file or its hand-over marks, not-handed-over, run, run-ended, refused or never-sent record) and, where there is one, the input whose figure was refused, and says the file is as it was. Usually it was writing an input for the engine; whether that input was sent is not said (an input read back from a pending file edited by hand may already have been sent to the engine). Orders sent before the stop are not undone: they may be open or filled at IBKR, and what was refused may be the report of one; `relay.py resolve --run-ended` on a pending file edited by hand to hold one prints a single `refused:` line naming the file and the input that holds it (the outbox report struck off with the settlement, when that holds it), and changes nothing | A fault in the adapter, or a file edited by hand. Leave the adapter stopped and delete or edit nothing. Check IBKR's open orders and today's trades against the engine's log ([reconciliation](../runbooks/reconciliation.md), "Find the cause"), and tell the developer, with the stop message (it names the file and the input) and anything that does not match |
| "Out of range float values are not JSON compliant" | The adapter tried to encode NaN or an infinity, which JSON cannot carry. Python's message names no file. Check the held reports, delivery files, Flex record, incomplete-read record, kept book bases, an outbox input's payload hash or the order copied for a retirement, an unsendable order's refusal or a never-sent settlement. A partial temporary file can remain, including `.basis.tmp`. The send-verdict writer (`verdict_record.py`, not yet connected to the adapter) also rejects these numbers and reports an encoding failure as `VerdictUnrecorded`. Orders sent before the stop are not undone: they may be open or filled at IBKR | A fault in the adapter. Leave the adapter stopped and delete or edit nothing. Check IBKR's open orders and today's trades against the engine's log ([reconciliation](../runbooks/reconciliation.md), "Find the cause"), and tell the developer, with the stop message and the line of the traceback that names the file (`reports.py`, `delivery.py`, `flex.py`, `incomplete_read.py`, `book_basis.py`, `loop.py` or `relay.py`) |
| "the saved order-ID mark ... cannot be read" or "is not a mark as this adapter writes one" | `PENDING_FILE.order-id` is damaged, so the adapter cannot tell which order numbers it has used. Nothing is sent | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** "When the file is corrupt", above. Never delete the file and start |
| "the saved order-ID mark ... is the mark of client ID ..., and this adapter is client ID ..." | The file was written under another client ID: the configuration's `client_id` changed, or `--pending` names another adapter's file | Put the right `client_id` or `--pending` back. If you changed the client ID on purpose, move the file aside and keep it: going back to the old client ID needs it |
| "could not be saved as used in" | Saving the order number in `PENDING_FILE.order-id` failed (a full or read-only disk). The file may hold the number, but this attempt handed nothing to IB Gateway. "About to send" stays written, and the order is in `PENDING_FILE.not-handed-over` unless that could not be written either | Leave the adapter stopped and mend the disk first. Check IBKR's open orders, executions and order history for `orderRef` equal to `CLIENT_ORDER_ID` before choosing a command. If any check is incomplete or unclear, leave the adapter stopped and ask. If IBKR shows the order at all, use `--sent` ([paper trading](paper-trading.md), "IB Gateway closed the connection as an order went out"). If there is no trace and the order was committed in today's session (New York date) and is still wanted, use `--resend`. Add `--journal ENGINE_LOG` if a fill, cancel or refusal released the order. The permission expires that day. If there is no trace and either it is a later day or the order is no longer wanted, use `--not-handed-over`. If the relay did not record the failed hand-over, `--not-handed-over` is refused. Leave the adapter stopped and ask in that case. After `--not-handed-over`, or after `--sent` for an order IBKR shows cancelled, expired or with no trace, follow the steps for [the engine side](#the-engine-side-of-an-order-ibkr-will-never-report-on): `resolve` alone leaves the engine waiting for an IBKR report that will never come. |
| "the highest order ID journalled, ..., could not be saved in" | At start, the number found in the runs could not be written to `PENDING_FILE.order-id` (a full or read-only disk). Nothing is sent | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Mend the disk, then start the adapter |
| "the next order ID, ..., is outside 1 to 2147483647" | The numbers have run past what an order can carry, or the file was written with far too high a number. The order is refused before "about to send" | Leave the adapter stopped and ask |
| "refused: ..." at start | The configuration (unknown or missing keys, a value of the wrong kind, `paper_sending_enabled` outside paper, a key that looks like a credential), the account (named in both places or neither, or written with quotes or spaces), the maintenance schedule, the Flex ledger (another account's), the server's time zone files, or the installed `ibapi` ("install the pinned build") | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Correct what it names; for `ibapi`, `sudo deploy/provision.sh twsapi` and `adapter` ([paper trading](paper-trading.md), "Installing IBKR's `ibapi` on the server") |

### The settling commands at a glance

The read-only status views for manual recovery are not yet available.
Use the commands below only after checking the orders in IBKR.

| Command | What it settles | Never use it |
| --- | --- | --- |
| `resolve ... --sent` | An order IBKR shows in any form (working, filled or cancelled): it is never sent again. For one IBKR shows cancelled or expired, the engine is not told, so go on to the engine side (below). Also an order stopped mid-send on an earlier day that IBKR shows no trace of, when `--not-handed-over` is refused: the engine is not told, so go on to the engine side (below) | — (it is always the safe answer once IBKR shows the order) |
| `resolve ... --resend` | An order committed **today** that IBKR has no trace of today: sent once more at its original limit, the same day only and more than 5 minutes before that session's close (from then on the adapter retires the order instead). An order released on a fill, a cancel or a refusal also needs `--journal ENGINE_LOG` | For an order IBKR shows at all (the command cannot check this: you must), or one from an earlier day (refused) |
| `resolve ... --not-handed-over` | An order marked "about to send" whose last attempt the adapter recorded as never handed to IB Gateway. Use it on any day once IBKR's open orders, executions and order history show no trace under its `orderRef`. The adapter never sends it and the engine is not told | For an order stopped mid-send with no such record (refused), or one IBKR shows: `--sent` |
| `resolve ... --never-sent` | Only the unmarked order refused for the waiting input, with `unsendable` set to `false`, once you know it must never go out. The relay keeps your reason. The engine is not told | For a link that is merely down today: that order goes out once the link is back. For an order IBKR can never accept or one outside a hard limit (refused): `retire` is its only settlement, since it tells the engine |
| `retire PENDING_FILE CLIENT_ORDER_ID --by NAME --reason "..."` | The order the adapter stopped at because IBKR can never accept it as it stands, or because it is outside a hard limit: journalled for the engine as a refusal with your name and reason, and the adapter goes on. Owner only, as `ti-trader` | For any other stop (refused) |
| `sudo -u ti-trader python3 adapter/ibkr/relay.py resolve --run-ended PENDING_FILE INPUT_ID --journal ENGINE_LOG --reason "..."` | The input an earlier run left unanswered, once a fresh run is running: the input and the orders it released unsent are never sent. It takes the input's ID, not an order's, and `ENGINE_LOG` is the fresh run's log. The command checks [all past settlements](redelivery.md#who-runs-the-commands), even after clearance. Before settling it checks any queued copy of the waiting input against its source and contents, including on retry. It never sets that copy aside, even with `--set-aside-malformed`. An ID conflict or a repeated settlement that adds nothing stops the command before it sets anything aside, records a settlement, removes outbox entries or clears the pending input. | Before you have checked IBKR and cancelled what the stop names; the command cannot check it. For an input of the run now running (refused). To finish an interrupted status-report or fill settlement. If the line is recorded and the input still waits, the command refuses, changing nothing. [Stop for a person](redelivery.md#an-interrupted-report-settlement). |
| `settle-ended-run PENDING_FILE --journal ENDED_LOG --by NAME --reason "..."` | Before you approve a fresh run, with the engine stopped: the orders the ended run released and the adapter never sent, written to a file for `operator approve -never-sent` ([re-delivery](redelivery.md)). Owner only, as `ti-trader` | While the engine runs or if `engine.lock` is missing, cannot be inspected or locked, or is not the same single regular file with one hard link at both checks. An unsafe outbox lock, a malformed queued retirement or a retirement to be removed that names a different releasing input also stops the command before any settlement or withdrawal. Leave the files intact and have a person check IBKR and the saved records. Lines already in `PENDING_FILE.never-sent` stay as they were. A line for an order you have since marked sent is not withdrawn, so **do not approve a fresh run with `-never-sent` from that file until a person has checked each line against IBKR**. |
| `acknowledge-correction` | IBKR's correction of a trade already recorded: passed over, never a second fill. A dry-run engine's own synthetic reports in `ENGINE_LOG` are skipped, here and by `acknowledge-late-fill`: they are never IBKR's | When the original was never recorded as a fill (refused) |
| `acknowledge-late-fill` | A trade on an order already recorded as ended: passed over, left to reconciliation | For a trade the log holds as a fill (refused). If the engine refused that fill, the command says so and what to do instead ([re-delivery](redelivery.md), "What can go wrong") |

Each command keeps your decision and reason in a file beside the pending
file: `.handover.decisions`, `.run-ended`, `.never-sent`, `.corrections` or
`.late-fills`. The adapter's other files there are `.lock` (never delete it),
`.handover` (the hand-over marks), `.refused` (what the sender refused and
why), `.not-handed-over` (an order that never reached IB Gateway), `.run`
(the engine run the waiting input was sent to), `.outbox` (inputs still queued),
`.outbox.lock` (never remove or replace it), `.order-id` ("The saved order number", above),
`.urgent-snapshot` and `.incomplete-read`. The
held-reports file (`.held`), the delivery record (`.delivered`), the staged
batch it names (`.delivered.staged`: the inputs of the market-data batch being
put in the outbox a part at a time) and the kept
previous-close books (`.basis`) sit beside the pending file too.

The adapter checks `pending.json.lock` when it takes the lock. It does
not detect a deletion or replacement while it runs. The folder
belongs to the adapter's user (`ti-trader`) and has mode `0750`, so only
that user or root can create, remove or replace the lock. Deleting or
replacing it by hand is outside the adapter's safeguards, just like
editing `pending.json` by hand.

### The engine side of an order IBKR will never report on

A retirement tells the engine the order ended. A `resolve` decision
alone leaves it released until IBKR reports on it. If IBKR never had the
order, no report comes. That is so after `--never-sent` and
`--not-handed-over`, and after `--sent` for an order IBKR shows no trace of.
It is also so after `--sent` for an order IBKR cancelled, or let expire,
before the adapter was back: IBKR does not repeat the status of an order that
is no longer open, so the engine never hears of the cancellation.

**Before any IRA clearance below.** A clearance must name every order of the
rebalance the engine still holds open, and it marks them **all** finished. If
one of them is still working at IBKR, or has traded and the engine has not
recorded the fill, the engine refuses its later reports, the adapter stops,
and the engine's book misses real trades. Starting the adapter can itself put
orders to work: it goes on to the other orders of the input it stopped on and
sends them if their session is still open. An order the adapter still holds
unsent does not show at IBKR, so "IBKR shows nothing working" is not enough.

**The rule: a clearance may name only**

- an order you settled with `resolve --never-sent`, `--not-handed-over` or
  `--sent` (never `--resend`: that order can still go out), which IBKR shows no
  trace of or shows cancelled or expired with nothing filled; or
- an order the adapter marked sent, which IBKR shows cancelled or expired with
  nothing filled.

**Every other order of the rebalance must first have its end in the engine's
log.** Read `journal-query orders -account <IBKR account ID> <log>` and
`journal-query fills -account <IBKR account ID> <log>` together, with
`-account` before the log (`orders` lists no fills). Judge each order by its
own client order ID, never by its stock and side: two orders can share both.
A released order has ended only when one of these holds:

- **Its fills cover it.** In `fills`, take only the rows with its
  `client_order_id` whose `engine` column says `accepted`. Match each
  `fill_id` to an execution at IBKR and count it once. Together they make up
  the order's whole quantity.
- **The log has its end.** `orders` has a `lifecycle-canceled`,
  `lifecycle-invalid` or `retired` row for that ID, and the engine did not
  refuse that report ([how to check](engine.md#a-venue-report-the-engine-refuses)).

If any other order has no such end, wait. If it never gets one, a row of its
says `refused` or `not recorded`, or you cannot tell, do not clear: ask the
developer. The full steps are in `docs/runbooks/missed-rebalance.md`.

After `--never-sent` or `--not-handed-over`:

- **An IRA** withholds the next rebalance (`rebalance-in-progress`) until you
  clear it: `operator rebalance-cleared` naming the rebalance and every order
  of it still open ([operator](operator.md), "A rebalance clearance").
  IBKR never received this order, but the clearance covers the others too, so
  follow the rule above first. The rest of
  that rebalance is never sent. A cleared sell still counts as being sold
  until a fresh run, so start one before the next month-end.
- **Boost** lists the order as one IBKR has not ruled on
  (`undecided_orders`) in every decision until you record a
  [Boost clearance](../runbooks/first-paper-order.md#boost-clearance).
  Use `operator rebalance-cleared` naming the decision and its one
  order. The clearance only takes it off that list, and Boost refuses it for an
  order IBKR has already named (that order was sent). A never-sent sell
  keeps counting as being sold, so every later exit in the run is smaller
  (as in dry-run: [engine](engine.md), "What dry-run simulates"), and a
  never-sent buy is not planned again, because the target in force has not
  changed. So clear it, reconcile, then start a fresh run you approve
  (`docs/runbooks/durable-log.md`, "Restarting an engine"): its first
  decision plans to the target from scratch.

After `--sent` for an order IBKR shows as cancelled or expired with nothing
filled, start the adapter, so that it finishes the input it stopped on (which
can send that input's other orders), then
follow the steps for an IRA or for Boost below: the order did reach IBKR, so
a Boost clearance, which says it was never sent, is wrong here too.

**An order the adapter marked sent itself**, and that was cancelled or expired
while the link was down, did not stop the adapter. There is nothing to
resolve (`resolve` refuses an order already marked sent), and it must not be
sent again.

- **An IRA, with nothing filled:** once the rule above allows it, follow
  `docs/runbooks/missed-rebalance.md`, "A stuck rebalance". If the order was a
  sell, start a fresh run too.
- **Boost, or any order that was part-filled before it ended:** there is no
  tested procedure. Do not clear it and do not place it again. IBKR repeats
  only the current day's trades, so a fill from an earlier day may never have
  reached the engine. Note what IBKR shows was filled, and ask the developer
  before you do anything else. **One exception:** if it was Boost's sale back
  to 98% and the sale is still needed, do not wait for an answer. Sell by hand
  now, as the bullet on that sale below says, and only what IBKR's current
  holding still requires.

The same holds for an order you marked `--sent` that was part-filled before it
ended, with the same exception.

After `--sent` with no trace at IBKR, you cannot be sure the order never
arrived. First check IBKR's order history for every day since, and that
nothing of it is open or filled. Start the adapter, so that it finishes the
input it stopped on. Then:

- **An IRA:** once the rule under "Before any IRA clearance" allows it, clear
  the rebalance. If the order was a sell, start a fresh run too.
- **Boost:** do not clear it. A Boost clearance says the order was never sent,
  and here you do not know that. After the session's end, reconcile and start
  a fresh run you approve: it does not wait for the earlier run's order, and
  it plans to the target from the account as it stands.
- **Boost, when the order was the sale back to 98%** and the sale is still
  needed: sell by hand **before** the fresh run, and do not wait for the
  session's end. An incident's one attempt counts as used, so the fresh run
  does not make that sale again (`settle-ended-run` does not settle an order
  marked sent). Follow "Selling by hand safely"
  ([states and kill switch](states-and-kill-switch.md#selling-by-hand-safely)):
  stop the adapter, then the engine; confirm at IBKR that nothing is working;
  sell. Once your sale has filled, read the holdings and the total cash in
  IBKR, and approve the fresh run with that book (`-positions`, `-cash`,
  `-currency`). Start its engine, then the adapter.

If IBKR reports on the order after the clearance or the fresh run, the engine
refuses the report and the adapter stops: reconcile ([operator](operator.md), "A report on a cleared
order").

**What stays open after `--sent` with no trace.** The adapter itself goes on
counting the order as due, even after a clearance or a fresh run, and no
command ends that today. The same is so for an order marked `--sent` that IBKR
shows as cancelled. Orders still go out. But the adapter stops after three
readings in a row, instead of going on trying, when IBKR leaves the positions
or the cash out of a start or reconnect reading, or when the reading for the
reconciliation owed after it keeps being cut off ("What can go wrong", below).

## Nightly Gateway restart

The Gateway normally restarts late each evening. If its connection fails,
or an account reconciliation is incomplete, including an incomplete read
of broker orders or executions, between **23:40 and 01:00
America/New_York**, the adapter stays running. Its journal says
`nightly Gateway restart; waiting quietly until ... before connecting again`.
It closes the failed session and makes no connection attempts during the
remaining window. It discards the incomplete read, sends nothing while
waiting and resets the read budgets. Order or execution mismatches still
stop the adapter inside and outside the window.
After an incomplete read, the adapter resumes automatically when the window
ends. A stop request still stops it promptly while it waits.

At 01:00 ET it connects again with a fresh normal attempt budget and reads
and reconciles the account afresh before sending anything. An unavailable
balance remains unavailable, never zero (ADR 0019). If the Gateway or its
account readings still fail outside the window, the usual bounded retries,
stop and paging apply. A successful reconnect does not clear an engine halt.

The adapter JSON configuration can override `nightly_restart_start`
(default `"23:40"`) and `nightly_restart_end` (`"01:00"`). The window is in
New York time. `nightly_restart_zone` defaults to `"America/New_York"` and
must be exactly `"America/New_York"` when explicitly configured. Any other
value is rejected. Times are `HH:MM`, start inclusive and end exclusive; an
earlier end means the following day. The start and end must both fall within
**22:00–03:00 inclusive**, and the window must not cross 03:00. The window
must be at most 120 minutes, measured from start to end across midnight when needed. Older
configurations use the default 80-minute window and now wait through it after
these failures. These daily retry-wait settings
apply even if the shared maintenance file is absent or empty. They do not
change that file's 1100/2110 restoration deadlines, the exit-3 Gateway healer,
or the service's `Restart=no` and owner veto rules. The shared schedule's
DST boundary rules below also apply to this nightly wait.

## A queued retirement is checked at IBKR before it is sent

ADR 0026's note of 2026-12-26 amends "The adapter" of its 2026-10-22
amendment. A retirement the adapter queued in its outbox
(`order-retired:<order>`, or `order-retired:<order>:<input>`, the
urgent-named form included) may wait there after the input that released
the order is no longer awaiting its reply. Just before it is sent, the
adapter checks it again:

- It reads its own record first. A retirement it cannot match to one order
  and its retiring input stops the adapter with nothing read, sent or struck
  ("Every stop, and the command that settles it", above).
- If the record already says IBKR showed the order, it stops at it with no
  read.
- Otherwise it reads IBKR's open orders and today's executions afresh, only
  on a link that is up and reconciled, and keeps the read only if the link
  did not change during it. A read made on an untrusted link is discarded
  and the retirement is held unsent until the link is reconciled; a read
  that does not end in time counts as a cut-off, exactly like the read for an
  order due, and the third outside the nightly window stops the adapter for
  a person. While it is held, every entry behind it waits too (fills and
  reports included). Only a read kept in full resets the cut-off count.
  A hold because the link went, was not reconciled, or changed during the
  read is not counted at all: it lasts until a reconcile and a read both
  complete, with no stop of its own, so a link that keeps changing under
  every read holds the retirement, and everything behind it, for as long as
  it does. The link's own alerts and the reconcile's cut-off count are what
  tell you.
- If IBKR shows the order (an open row of any status, `Cancelled` included,
  or only an execution today), the adapter records it at the broker, keeps
  the retirement queued and unsent, and stops. Every later start reaches it
  first, ahead of any fill or report recorded behind it, and stops again,
  with none of them delivered, whatever IBKR shows then, until you run
  `relay.py resolve <pending> <order> --sent`, which strikes off every
  retirement of the order.
- If IBKR shows nothing, it is sent once, as before.

The urgent-named form is held and kept the same way: the extra snapshot's
clean-up at each turn and start strikes only the snapshot's own inputs,
never a retirement named after one.

The same gate on a reconciled, unchanged link now covers the relay's read
for an input awaiting its reply too: such an input is held and asked for
again after the reconcile rather than judged on that read.

Cost: one `reqAllOpenOrders` and one `reqExecutions` per queued
retirement, each up to `request_timeout`.

Stated limits:

- An order IBKR ended in an earlier session is in neither list (executions
  reach back only to midnight; ADR 0025 point 5), so it is not seen. Reading
  completed orders is a follow-up.
- A retirement already sent and awaiting the engine's reply is asked for
  again byte for byte after a restart with no new check (ADR 0027 section 4).
  A follow-up would check it.
- In each case the engine's refusal of a later venue report on a retired
  order is the backstop, and it holds only once IBKR reports on the order.
- A quiet open Boost order after a delivered retirement sends no venue
  report. Momentum refuses a broker listing that shows a retired order,
  and from Boost rules 1.53.0 (built, not yet installed) Boost refuses
  such a listing too ([boost](boost.md), "IBKR lists a retired order").
  Until 1.53.0 is installed, a quiet open Boost order has no engine
  backstop.

Built, not yet installed.

## Scheduled interruptions and stopping during a wait

The owner decision of 2026-10-31 treats IBKR's nightly server reset and
weekend maintenance as expected interruptions. On Saturday 2026-10-31 IBKR
announced maintenance from 10:00 to 12:00 ET, then IBKR's paper host became
unreachable at 15:11 ET and Client Portal showed "NAV calculation currently
unavailable" for the paper account. The weekend before, the account could
not be read on Sunday evening 2026-10-25 and the link was lost again for
five minutes on Monday 2026-10-26 at 13:00 ET. When IBKR's paper system
returns on a weekend is not yet established, so the default is provisional:
all of Saturday and Sunday through 14:00 ET, to be revised from the times
this server records. Edit the file when IBKR's pattern becomes clear.
The 2026-10-31 outage also established that waiting alone need not recover the Gateway: its 2110
cleared only after a Gateway restart. The adapter therefore waits quietly
until a fixed bound, then stops. It never restarts the Gateway itself; the
Gateway healer may, as below.

The shared schedule is `/etc/trend-investing/ibkr-maintenance.json`, read at
adapter start before any connection. `sudo deploy/provision.sh services`
installs it from `deploy/etc/ibkr-maintenance.json.example` only if absent;
reruns preserve the owner's edits. `provision.sh adapter` does not install the schedule.
For an existing server, install just this
file with `sudo install -m 0644 deploy/etc/ibkr-maintenance.json.example
/etc/trend-investing/ibkr-maintenance.json` **only if the destination does not
exist**. Edit the file when IBKR's pattern changes, then restart the adapter.
`--maintenance FILE` selects another path.
Without the file there are no scheduled windows: a connectivity loss gets
the existing five-minute (`restore_timeout`) wait and reconnect. The
30-second client-id grace after the adapter's own close and the prompt stop
during any wait apply with or without the file. `{"windows": []}`
also means no scheduled windows. Malformed JSON,
duplicate keys, unknown fields, invalid days, times or zones refuse startup
with a reason. The startup journal names the schedule file and every window
loaded (days, start, end and zone); a missing file says plainly
`no schedule file exists; no windows apply`. Check this line in the dry-run
journal before leaving the adapter for the night.

The file is an object containing a `windows` array. Each entry contains
`days` (a list of `Mon` through `Sun`, or `["daily"]`), `start` and `end`
(`HH:MM`, with **24:00 allowed only as an end** meaning the next midnight),
and `zone` (an installed IANA zone). Days name the day a window
starts; an end earlier than its start means the next day. Equal written start
and end, or windows covering the whole week without a gap, are refused. Validation
checks every day of the startup calendar year, including both DST transitions.
The shipped windows are daily **23:40–01:00 America/New_York** (a five-minute
margin before the reset window), plus Saturday **00:00–24:00** and Sunday
**00:00–14:00** in the same zone.
Starts are inclusive and ends exclusive. Overlapping or touching windows
are merged: Friday night's outage may wait until Sunday 14:00, including
across the 2026-11-01 fall-back (that Sunday end is 19:00 UTC).
For a nightly window alone on that fall-back, its end is the **later 01:00**, 06:00 UTC.
Repeated start times use the earlier occurrence; a nonexistent spring
boundary rolls forward across the clock gap. All deadline arithmetic uses
UTC and a monotonic elapsed-time bound, so a clock rollback cannot extend
an outage indefinitely.

The deadline is fixed when the adapter consumes 1100 or 2110, at
**max(window end, loss time + restore_timeout)**: even a loss just before
window end gets the deployed five-minute minimum. Repeated loss notices do
not renew it. The scheduled wait journals
`ibkr link: IBKR servers lost inside the scheduled window ending HH:MM ZONE; waiting until UTC-DEADLINE`
once at its start and at most once per hour. On the fall-back night the end
reads `01:00 EST, the later one` if the configured window ends at that repeated
hour; the shipped weekend window ends at `14:00 EST`.
Restoration (1102, or the existing data-lost restoration 1101) must have been
received before both the wall-clock and monotonic deadlines, even if it is
processed later. A clock rollback cannot admit a late restoration.
Before checking expiry or reconnecting outside a window, `maintain()` drains
only the callbacks queued at entry, including pending callbacks, stopping
early if the loss clears; newly arriving traffic cannot prolong that drain.
Restoration requires reconciliation before sending.
A socket that actually closes is still reconnected; an open socket is kept
through the scheduled wait. A safety close requested during an incomplete
read remains deferred until restoration, as before.

| Loss occurs | Restored before bound | No restoration by bound | SIGTERM during wait |
| --- | --- | --- | --- |
| Inside a scheduled window | Keep the session and reconcile | The adapter closes and exits **3**, with `IBKR connectivity did not return by the end of its scheduled window; a Gateway restart is the remedy` | Close, exit **0**, `ibkr adapter stopped on request`, within one second |
| Outside all windows | Keep the session and reconcile | After `restore_timeout` (deployed: five minutes), close and reconnect | Same clean stop within one second |

Once nextValidId has accepted the session, even before its volunteered-list
read finishes, closing that session is an own close. After such a close, the
adapter retries a 326
(`client id in use`) with growing, capped backoff for up to **30 seconds**
from the close, with a final connection attempt at the 30-second end (using
the bounded handshake timeout), always with the same client ID (ADR 0025
point 3). Every pause names the wait and the remaining grace. Refused attempts never renew
that grace; a persistent 326 then stops as a foreign holder. A 326 at initial
startup, or after Gateway itself closed the socket, still stops immediately.
A restored session needs no reconnect unless a deferred safety close was
requested; a scheduled expiry never reconnects, so cannot encounter 326.
SIGTERM also interrupts the reconnect backoff, the stale-ID grace, and
reconciliation pauses, an in-progress socket connect and reader cleanup
within one second, with the same clean-stop line.

Exit 3 is distinct from fault/refusal exit 1, but is deliberately nonzero:
`Restart=no` leaves the unit failed. Two things then start. The unit-failure
notifier sends its notice with the Gateway remedy. The Gateway healer
(`ti-gateway-heal@`) checks whether it may act. If it may, it restarts the
Gateway and starts this adapter, and you do nothing. An open
`IB Gateway is logged in but IBKR's servers are unreachable` notice for this
Gateway takes precedence. Stop for the developer. Do not restart the Gateway
or start its adapters yourself. Only without that notice, if the healer stands
down, follow its `gateway-heal:` row ([server](server.md), "Gateway healer").

This does **not** promise one notice for the outage. After 3 hours 10 minutes
of unrestored link loss, the reporter's next firing also says `IB Gateway is
logged in but IBKR's servers are unreachable`. During a long Saturday window
that can come before the unit-failure notice; after a short nightly expiry it
can be a second one if nobody restores the link. The reporter reads the same
schedule file: inside a window, and not near a session, it marks the notice
"scheduled IBKR interruption" and does not ring your phone
([alerts and dashboard](alerts-and-dashboard.md)).

**If the adapter cannot close cleanly as it stops.** Stopping waits up to 60
seconds for a step in flight (an order's hand-over, or an edit of the
adapter's record). If that step never ends, the close fails, and the journal
always says so: `ibkr relay did not close at the stop (<the stop>):
RelayCloseTimeout: ...`. What the adapter was stopping for decides the rest:

- A stop you asked for with `systemctl stop`: `TimeoutStopSec=60` starts
  first, so it should end first. systemd then kills the adapter and shows the
  unit as failed, with no line about the close (not rehearsed on the server).
  If the close fails sooner, for another reason (an error closing a file, say),
  the stop is still exit 0, `ibkr adapter stopped on request`: the unit does
  not show as failed and **nothing pages**, so the journal line is the only
  sign.
- A stop for a person is still exit 1, and its last line still gives its own
  reason, not the close.
- A scheduled expiry is **not** exit 3. It exits 1 with `adapter stopped:
  RelayCloseTimeout: ...`, so the Gateway healer does not restart it and the
  account waits for you. The line before it names `MaintenanceExpired`.

If an IBKR-unreachable notice is open for this Gateway, stop for the
developer. Otherwise, before you start the adapter after any of these,
check the last order at IBKR. An order left marked "about to send" is never
sent again by itself. If IBKR does not show it, the next start stops and names it
([redelivery.md](redelivery.md)).

Tests: `test_maintenance.py`'s `test_loss_matrix` covers inside/outside and
restored/not restored for both 1100 and 2110, with stale 326 where a reconnect
can occur. `test_stop_matrix_interrupts_an_entered_wait` sets stop from a
thread only after restoration, stale-ID or reconnect waits begin.
`test_loss_just_before_window_end_gets_five_minutes` checks the minimum and
`test_wall_clock_rollback_does_not_extend_wait` checks the monotonic bound.
`test_restoration_receipt_honours_monotonic_deadline_after_rollback` checks
both restoration codes at either side of that bound, through `pump()` and
`maintain()`, including timely receipts processed late.
`test_queued_notices_cannot_postpone_expiry_or_reconnect` checks continued
arrivals during both scheduled and outside-window losses.
`test_shipped_schedule_covers_weekend_until_sunday_afternoon` checks the
installed example's merged weekend, exclusive end and both DST transitions;
`test_end_of_day_is_allowed_only_as_an_end_and_keeps_weekly_gap` checks 24:00.
`test_sigterm_waits` sends real SIGTERM to
CLI subprocesses in each wait; `test_boundaries_overlap_weekday_and_dst_night`
checks the DST boundary; `test_stale_id_grace_is_fixed_and_foreign_id_at_start_is_immediate`
checks the hard grace. `test_cli.py` checks startup refusal, exit 3 with
the remedy, and each stop's exit status and reason when the close fails. Fixtures are synthetic; no real Gateway was used.

## What can go wrong, and what the adapter does then

| What you see | What the program does | What you do |
| --- | --- | --- |
| A reading of positions or cash that stays incomplete: right after a start or reconnect IBKR does not give the positions list or the cash balance, and no order is due (no input awaits the engine's reply, no order is being handed over or allowed to be sent again, IBKR shows no working or pending order, and every order the adapter sent is known to have ended (ADR 0025 and ADR 0019, amended 2026-12-14, clarification 1). An order the adapter sent is due unless a terminal report for it (cancelled or refused, or fills of its whole quantity) is recorded in the engine's log, the adapter's settlements or its outbox, or IBKR's own read shows it ended (its executions reach the order's whole quantity). The whole quantity is the one the engine's committed release of the order names, whether or not IBKR sent any status the adapter records (an order IBKR reports straight as Filled leaves no lifecycle report, only its fills); a release whose quantity cannot be read never counts as filled, so the order stays due, and so does an order the engine's logs release more than once with different quantities: the adapter cannot tell which is its whole quantity, so no fill or execution ends it. A file the adapter cannot read while judging this (the input awaiting its reply, the hand-over record, the settlements, the engine's logs, the outbox) counts as an order due, a field stated twice included. The running check's refusal ("Saved margin readings refused while running", `WhileRunningRefused`) is never counted that way, as due or as not due. The running check can stop the adapter at the top of a turn or just before a part read from the staged file enters the outbox. Neither check runs inside these reads. If a read ever raises that refusal, the adapter stops for a person at once, with no try counted, no episode record written and every file kept as it was at the refusal, except that the stop removes the open incomplete-read episode record, as at every stop for a person. The list of what waits behind the read (`deliveries_waiting`, below) still names a file it cannot read as waiting rather than stopping, but never the running check's refusal: one raised while reading the market-data deliveries or the outbox for that list stops the adapter the same way, with no try counted and nothing written from the refusal on, the open episode record removed at the stop. A stated limit: that stop pages as the adapter's failed unit (the row "The adapter's unit failed", below), not as a delivery waiting. Your ntfy server and the alerts repository hear of it at once unless an open maintenance window holds it (a window holds all three). Outside the period near a session (weekdays 05:30–16:00 ET on an NYSE session day), with `TI_ESCALATE_AFTER` at its default `session`, your phone hears of it only when the next such period starts, and only if the unit is still failed then, where a delivery waiting reaches the phone at once at every hour and is never held ([alerts and dashboard](alerts-and-dashboard.md), "Paging invariant" and "Maintenance windows"). The adapter is stopped and sends nothing meanwhile, which is the fail-closed outcome. An acknowledgement alone does not end it: an order IBKR acknowledged that no longer appears in IBKR's open-order list, with no terminal report recorded, is one whose end the adapter cannot tell, so it is due; so is an order sent whose report never came, as when the link drops right after the hand-over, and one only partly filled. A terminal report the adapter holds while it waits for an execution's commission does not count until it is recorded. An order from an earlier run of the chain that never ended this way stays due until a person settles it with `relay.py resolve` (`--never-sent`, `--not-handed-over` or `--run-ended`) or `relay.py retire`; `resolve --sent` marks it shown at IBKR and does not settle it. Anything the adapter cannot read about these counts as an order due). The journal says `ibkr waiting for a complete IBKR reading since <time>: ...`, then `ibkr incomplete read <n> of an episode since <time>: ...; read again in <s>s` | Keeps its link, sends nothing to the engine or IBKR, and reads again after 1, 5 and 15 minutes, then every 30 minutes, until a read is complete and matched (ADR 0019 and ADR 0025, amended 2026-12-14). It does not exit. Each incomplete read rewrites the episode record, `<pending>.incomplete-read` beside the adapter's pending file (for Boost `/var/lib/trend-investing/adapters/boost/pending.json.incomplete-read`, for an IRA `/var/lib/trend-investing/adapters/<instance>/pending.json.incomplete-read`): a JSON object, version 1, with exactly `started` (the first incomplete read, UTC), `start_known` (false when an earlier record could not be read, or the server's clock stepped back: it is before the record's latest read, or the adapter's own measured time since the start says 60 minutes while the clock does not; either way the 60 minutes may already have passed), `attempts`, `last_read` (never before `started`), `reason` (what was unread), `deliveries_waiting` (what waits behind the read: each market-data file of the run not yet sent, as `stream file <name>`, a market-data batch being sent, as `stream batch <snapshot> (<files>)`, and while the link is not matched the ID of each other input in the outbox) and `order_due` ("" when none, or when it was not judged: it is not judged for a reading after the close that was cut off, the next row). It is written whole, synced and then renamed into place, at each incomplete read and, without counting a read, as soon as a delivery starts waiting or the measured time passes 60 minutes. A restart keeps its start and count, so the 60 minutes are not reset and no read is counted twice. It is removed when a read is complete and matched (unless a reading after the close is still owed, the next row; a record the adapter cannot read may be such a one, so it stays until the next incomplete read or finished reading after the close), and whenever the adapter stops for a person: every stop that ends with exit status 1 once the adapter holds its lock (an order due, a report on an order it cannot read or state, an order or trade that names no account, the connect attempts used up, and any other), so a later start never resumes an episode that has paged. A stop you ask for keeps it, and so does a scheduled expiry (`MaintenanceExpired`, below; exit 3, or 1 if its close fails); after exit 3 the Gateway healer can start the adapter again: the restarted adapter resumes the episode, so the 60 minutes run on (ADR 0025, amended 2026-12-14, clarifications 4 and 5). A record that cannot be removed at a stop is logged (`ibkr incomplete-read record ... could not be removed`) and changes neither the stop's message nor its exit status. With an order due, the earlier rule holds: three reads in a row, then the stop "could not be read in full ... an order is due" (the record names the reason meanwhile, and is removed at the stop) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** The record is the adapter's hand-off for the page: one page once the reading has stayed incomplete for 60 minutes, and one at once naming the deliveries waiting behind it. The adapter has no alert path of its own; the reporter, which sends every alert, pages from this record at its next firing (every 5 minutes), each page once per episode, and keeps what it has paged in its own state file (the three alerts in the rows below). The account's dashboard card shows `waiting for a complete IBKR reading since <time> (<n> attempts, latest read <time>)` from the first incomplete read until the record is removed, and `adapter reading state unknown` when it cannot trust the record ([alerts and dashboard](alerts-and-dashboard.md), "The adapter's wait on the card"); the journal and the record say what was unread. Check IB Gateway is logged in and has IBKR's servers (`docs/runbooks/gateway-login.md`); the adapter reads again on its own. Never edit or remove the record by hand |
| A reading after the close that keeps being cut off: IBKR does not finish its positions, open orders or account values in the reading taken for the day's stream, or the link goes during it, though each reconcile in between succeeds. The journal says `ibkr account read: IBKR had not ended its positions when the read gave up ...`, then `ibkr reconciled ...`, over and over, and once `ibkr waiting for a complete IBKR reading since <time>: the reading after the close at <close> was cut off: IBKR did not finish its positions`; the batch's line stays `outcome=waiting` | Delivers nothing of the session, makes the link again, reconciles it and takes the reading again at once, with no limit on the tries. Whether an order is due is not judged at such a cut-off yet, so the record's empty `order_due` does not say that none is, and there is no stop after three tries. Each reading cut off is counted in the episode record of the first row above, whose `reason` then begins `the reading after the close` and names what IBKR did not finish. Its `deliveries_waiting` is empty, so one cut-off that passes with the next reading pages nobody. Only a reading after the close that IBKR finishes (this session's, or the next one's when both go as one batch; delivered, or held by the adapter because the account changed between its reads, say), or a stop of the adapter for a person, ends this episode: a good reconcile does not, after a restart either, so the 60 minutes run on. They run on too while the adapter takes no reading at all (the batch held for the next session's file, or waiting for the executions proof or a commission), since nothing then shows that IBKR answers in full, so the page can come during such a wait. The `reason` then also names the wait, for example `; no reading is taken now: the batch is held for session 2027-01-15's closes file`, until a reading is taken again; no read is counted for it and there is no second page (ADR 0025, clarification of 2026-12-15, "How it is built"). An adapter with no streams folder takes no such reading, so there a good reconcile ends any episode. If a cut-off cannot be written to the record, the adapter stops (`ibkr the incomplete-read record could not be written, so the adapter stops: ...`) and its exit pages; no reading is lost. If only the name of a wait cannot be written, the adapter goes on, tries again at each step of the wait, and the journal says so once (`ibkr incomplete-read record ... could not be written (...) to name the wait (...)`): a whole record stays with the episode's start, so the page still comes, with or without the wait's name. If that line also says `mark its start unknown`, the server's clock stepped back, and the page may be late by that step until a write succeeds, or still late by it if the adapter restarts before then. If the record cannot be removed, the journal says so (`ibkr incomplete-read record ... could not be removed`) and a finished reading is still delivered, or a stop keeps its own reason. While it runs, the adapter tries the removal again at each good reconcile (while a reconciliation is owed, the next row, once that is recorded) and each finished reading after the close, and logs the line again if it still fails. If it restarts before the record is gone, it takes the record for an open episode until a reading after the close finishes or the adapter stops for a person, so an episode that has already paged may not page again for reads left incomplete meanwhile. An incomplete read at a reconnect meanwhile joins the same episode, waits its own 1, 5, 15 and then 30 minutes, and adds `; since then, at a start or reconnect: ...` to the reason; a delivery waiting behind that read pages at once, as below. A reading cut off inside the nightly window is not counted | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing until the 60-minute page in the next row. Then, if the page's text says `no reading is taken now: ...`, the adapter is waiting for what it names and goes on by itself when that comes; otherwise check IB Gateway as that row says. If the journal says the record could not be written or removed, check the server's disk (full, or read-only) and the rights on the adapter's folder; if the adapter stopped for it, then start the adapter again. The session's data goes to the engine on its own once a reading is finished |
| A reconciliation owed after a start or reconnect that keeps being cut off: the link is made again and matched each time, but IBKR does not finish its positions, open orders or account values in the reading that follows for the engine, or the link goes during it. The journal says `ibkr account read: IBKR had not ended its positions when the read gave up ...`, then `ibkr reconciled ...`, over and over | Sends the engine no reconciliation and nothing of a new session, makes the link again, matches it and reads again at once, with no back-off: with no limit on the tries while no order is due, and at most three in a row when one is. Each reading cut off is counted in the episode record of the first row above, with the `reason` `the reconciliation owed after the start or reconnect was cut off: ...`. Whether an order is due is judged afresh at each cut-off, as in the first row, and the record's `order_due` says why. An open-order list IBKR did not finish counts as an order due, and so does the link going during the reading, since the adapter then cannot tell. At the third such reading in a row with an order due, cut off or left without positions or cash, the adapter stops for you ("... was cut off: ...; an order is due (...), so the read was tried 3 times in a row"; ADR 0025, amended 2026-12-14, clarification 1), its exit pages and the record is removed. The good match between two tries does not start that count again; a reconciliation read in full and recorded does, as do a reading left incomplete with no order due and a restart of the adapter. So does the adapter's own wait through the nightly window, which it makes when the match itself is left incomplete there, or when the reading is left without positions or cash for the third time there. A reading cut off inside that window is not counted and leaves the count as it was, as does a link that only drops and comes back there. A delivery waiting behind the reading is named in `deliveries_waiting` only from the second cut-off in a row, so one brief cut-off that recovers pages nobody at once; the 60 minutes still run from the first, and until a second cut-off comes only the 60-minute page can come (when the link does not come back, say, or the next reading is held while an execution awaits its commission, or is discarded because an order report or execution arrived during it). Only a reconciliation read in full and recorded, or the episode's end, starts the row of cut-offs that names a delivery again. A read that left positions or cash unread names its deliveries at once, and a cut-off after it keeps naming them. After a restart the record decides: if it shows such a cut-off or unread read, or cannot be read, the next cut-off names the deliveries. In an episode a reading after the close began, the record goes on showing one after the reconciliation is recorded, so the first cut-off after a restart can then page at once (ADR 0025, clarification of 2026-12-15: the second-cut-off rule is ratified by the owner on 2026-12-16; the rest is build detail, "How it is built", and the page at once after a restart is a known limit there). A read in the same episode that then leaves positions or cash unread adds `; since then, at a start or reconnect: ...` and waits its own 1, 5, 15 and then 30 minutes, in which no cut-off counts; after a restart the wait starts again at 1 minute, whatever was left unread before it. A good reconcile does not end the episode while that reconciliation is owed, after a restart either; it ends when the reconciliation is read in full and recorded, or the adapter stops for a person. In an episode a reading after the close began (the row above) it joins that one, which only a finished reading after the close, or a stop, ends. A reading cut off inside the nightly window is not counted. If it cannot be written to the record the adapter stops and its exit pages. If the record cannot be removed once the reconciliation is recorded, the journal says so (`ibkr incomplete-read record ... could not be removed`), the adapter goes on, and it tries again as in the row above; a cut-off before that starts an episode of its own. If it restarts before the record is gone, it takes the record for an open episode until the reconciliation owed is recorded (or, when none is owed, until the first good reconcile), so an episode that has already paged may not page again for reads left incomplete meanwhile, and the first cut-off names the deliveries at once | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If the adapter stopped with "an order is due", follow that message's row in the stops table above. If the journal says the record could not be written or removed, check the server's disk and the rights on the adapter's folder, as in the row above. Otherwise nothing until a page: one at 60 minutes (the next row), and one for a delivery waiting behind the reading, from the second cut-off in a row (the row after it). Then check IB Gateway as those rows say. |
| `<account>: waiting for a complete IBKR reading since <time>` (urgent, any hour): the adapter's start-up or reconnect read has stayed without positions or cash for 60 minutes, or its reading after the close, or the reconciliation owed after a start or reconnect, has been cut off for 60 minutes (the two rows above; for the reading after the close the page's text then says `the reading after the close ... was cut off`, names the wait if the adapter is taking no reading now; for both cut-offs the text says that the link is made again and the reading taken again at once, not the every-30-minutes wait of a start-up or reconnect read), or the reporter cannot trust the time (the record's start is unknown because an earlier record could not be read, or the server's clock is before the record's start or latest read, or the adapter marked the start unknown after a clock step). `<time>` is the episode's first incomplete read, UTC, or "an unknown time" | The reporter read the adapter's episode record (`<pending>.incomplete-read`, the row above) and paged once for this episode; it does not remind. Its text gives the latest read, the number of reads, what was unread and, when one is due, why an order is due (then the adapter stops after three reads in a row). Nothing is sent to the engine or IBKR meanwhile (ADR 0019 and ADR 0025, amended 2026-12-14). When a read is complete and matched the adapter removes the record, the reporter forgets the episode, and a later episode pages again | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise check IB Gateway is logged in and reaches IBKR's servers (gateway login runbook); the adapter reads again on its own and sends nothing that waits for it until a reading is complete. **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** The runbook is `docs/runbooks/gateway-login.md`. If the Gateway looks healthy and the reading stays incomplete, restarting the adapter resumes the same episode and does not page again; a Gateway restart (`sudo systemctl restart ti-gateway`, or `ti-gateway@<instance>`) is the next step. Never edit or remove the record |
| `<account>: delivery <name> waits for a complete IBKR reading`, or `<account>: <n> deliveries wait for a complete IBKR reading` (urgent, any hour): market data for the engine, or another input in the adapter's outbox, waits behind an incomplete start-up or reconnect read (for a reconciliation owed that was cut off, from the second cut-off in a row) | The reporter pages at once, one page naming the deliveries waiting (the first five, then a count), and again only when another delivery starts waiting in the episode, whether or not the 60-minute page has gone (ADR 0025, amended 2026-12-14, clarification 3). A waiting delivery is not an order due: the adapter keeps waiting, and the delivery goes to the engine once a read is complete and matched | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise check IB Gateway is logged in and reaches IBKR's servers (gateway login runbook); the delivery goes to the engine on its own once a reading is complete. **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing is sent by hand. If the session's data must reach the engine before the close, work the Gateway as for the 60-minute page above |
| `<account>: the reporter cannot read the adapter's incomplete-read record` (operational, said once): the record is there but is not the adapter's whole record, version 1, or the reporter's user cannot read it; or the adapter's folder, `adapters/<instance>`, is missing, cannot be reached or is not a folder ("the adapter's folder cannot be read: ..."); or the reporter's unit names a record in another account's folder ("the incomplete-read record belongs to <x>, not <y>"), or in a folder named for the account but not under `adapters/` ("the incomplete-read record is not in the adapter's folder adapters/<instance>"), or at a path that cleaning would change, such as a removable `..` or `.`, a doubled `/` or a trailing `/` ("the incomplete-read record's path is not a plain path"), which it does not read | The reporter cannot tell whether a page is due, so it says so once rather than stay silent (ADR 0019, "Alerting"). Its text gives the cause, never the path. A missing record means no episode only while the adapter's folder is there; a missing folder forgets nothing the reporter has paged, so an open episode is not cleared by it and does not page again when the folder comes back. A firing that finds no record in a folder that is there, or reads it again, clears the notice, so a later fault is said again. An adapter that takes readings after the close keeps a record it cannot read through a good reconcile, since it may belong to such a reading: it stays until a reading after the close finishes or an incomplete read replaces it, or the adapter stops for a person | Read the adapter's journal for "waiting for a complete IBKR reading" and check IB Gateway yourself until the record reads again; never edit or remove the record. Check its owner and mode with `sudo ls -l /var/lib/trend-investing/adapters/<instance>/` (ti-trader, readable by its owner); a missing folder means the server's disk or provisioning is wrong, not that the episode ended. For "belongs to", the reporter unit's `-incomplete-read` must name the account's own folder. Tell the developer with the notice's text |
| A warning in the IRA adapter's journal: `ibkr contract for XYZ not resolved, so it has no mark and the engine refuses any order for it (missing-mark): ...` | IBKR did not answer the contract request for that name with exactly one US-dollar stock on SMART (its reason follows: error 200 "No security definition", N contracts, another currency or kind, no answer in time, or a contract number that differs from `con_ids`). The adapter delivers the batch without a mark for that name only; every other name is marked. The engine refuses any order for it (`missing-mark`) and goes on with the rest | Look the name up in IBKR (Client Portal, the contract search). A name that changed ticker or was delisted needs nothing: the next month ranks afresh. One that should resolve: tell the developer, with the warning. The engine releases no order for the name meanwhile, in dry-run or paper |
| The probe says `--mode` is required and exits 2 | The command omitted the expected mode. No checks ran | Run the probe again with the mode you expect the adapter to be in, such as `--mode paper` for either account today |
| The probe prints `probe: FAIL ...` and ends `probe: FAILED, <n> check(s)` | The probe found a check that did not hold in this start's journal or the engine's log: no start line or more than one, a client ID or mode different from the one you specified, no connection or reconciliation, no batch queued when one was due, a batch not delivered in full, an account snapshot not at the version the engine reads or without its cash, a mark without its contract, an order sent in dry-run or refused for a missing mark, or a file it cannot read | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Read the `FAIL` line: it says what is missing. A stop of the adapter shows as `FAIL the adapter stopped: ...`; settle it from "Every stop, and the command that settles it", start the adapter and run the probe again. Record the output in the ticket |
| `refused: the configuration ... names client_id 11, but the instance's settings give 12 (TI_ADAPTER_CLIENT_ID)` | An IRA adapter's configuration names another account's client ID (a copy of Boost's file, say); it does not connect | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Set `"client_id": 12` in `/etc/trend-investing/adapters/trad-ira.json` (or restore it from `trad-ira.json.example`), then start the adapter |
| `ti-adapter@boost: the Boost account has its own adapter unit, ti-adapter-boost.service` and the unit failed | Someone started the template's boost instance; the template refuses it, so Boost never gets a second adapter | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing to settle: start Boost's adapter as `ti-adapter-boost`. `sudo systemctl reset-failed ti-adapter@boost` clears the failed instance |
| The link to IB Gateway drops | Reconnects under the same client ID; reads IBKR's open-order list until two reads in a row agree, then the account, which must show the same working orders (both are read again if the orders changed meanwhile), and matches IBKR's orders, trades and balances before anything is sent; never resends an order IBKR already has, and an order that is still working is matched, not reported missing. A drop during those reads, including one because IBKR's open-order messages never paused for 2 seconds within 10, is reconnected the same way; but if the link is dropped during three reconciles in a row with none completed between them (a Gateway that keeps its connection up while another client or IBKR's own app keeps working the account's orders), the adapter stops (`ReconcileIncomplete`, "the link to IB Gateway was dropped during 3 reconciles in a row (last: open-orders-never-quiet)"; "last: gateway-lost-ibkr" means IB Gateway kept losing IBKR's servers, not another client working the orders). An order placed by hand that fills while the adapter reads the account shows in no open-order list, so its execution has the orders and the account read again, and the start or reconnect then stops on it ("no order the engine released explains"). After three disagreements in a row, or four account reads that never agree with the orders, it stops (`ReconcileIncomplete`, "the link is not reconciled and nothing is sent") | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** During the nightly retry window it waits and retries after the window ends ("Nightly Gateway restart" above). Outside it, nothing unless it gives up (`docs/runbooks/gateway-login.md`) or stops with `ReconcileIncomplete`. A stop is never restarted for you: the unit files say `Restart=no` (`deploy/systemd/ti-adapter-boost.service` for Boost, `deploy/systemd/ti-adapter@.service` for the Traditional IRA), so `systemctl status` of the stopped account's own unit (Boost: `ti-adapter-boost`; Traditional IRA: `ti-adapter@trad-ira`) shows it `failed` and that unit's journal ends with "adapter stopped: ReconcileIncomplete: ..." and the reason. Nothing reaches the engine while it is stopped, so if you miss it, the reporter's "no engine heartbeat" alert pages you once 2 sessions have closed with the engine's log unchanged ([alerts-and-dashboard](alerts-and-dashboard.md)). Look at IBKR's open orders and at what else is logged in to the account (TWS, the mobile app, another API client): once nothing is being placed, filled or cancelled, start that account's adapter again, and only that one (`sudo systemctl start ti-adapter-boost` for Boost, `sudo systemctl start ti-adapter@trad-ira` for the Traditional IRA) |
| Right after a start or reconnect (most likely just after IB Gateway's nightly reset), IBKR does not finish sending its open orders or the day's executions within `request_timeout` (10 seconds). The journal says `ibkr reconcile read again (1 of 3): IBKR's executions did not end within 10s; nothing is sent until a read is complete`. On 2026-12-05 at 01:00 New York this stopped the Traditional IRA's adapter on the first slow read; it now reads again | Throws the incomplete read away and reads IBKR's orders, executions and account again from the start, sending nothing until a read is complete and matched. A slow executions list is asked again on the same connection (each executions request has its own number, so the late end of the first can never complete the second); a slow open-order list has no number, so the connection is dropped and made again first. Three reconciles in a row cut off this way, or by a dropped link, with none completed between them, stop the adapter (`ReconcileIncomplete`, "IBKR's open orders and executions could not be read in full in 3 reconciles in a row (last: missing executions, not ended within 10s)"). Inside the nightly window (23:40 to 01:00 New York) it does not read again at once: it waits until the window ends ("Nightly Gateway restart" above). The time limit for each read is not lengthened: three reads give IB Gateway at least 30 seconds, and the manual restart on 2026-12-05, 21 minutes later, read the account at once | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing while it reads again. If it stops: check IB Gateway is logged in and has IBKR's servers (`docs/runbooks/gateway-login.md`), then start the adapter again (`sudo systemctl start ti-adapter-boost`, or an IRA's `sudo systemctl start ti-adapter@trad-ira`); its start reads and matches the account in full before anything is sent |
| With an order due (the engine has just released it, or a start asks again for an input a stop left awaiting its reply), the adapter reads IBKR's open orders and executions to check the order is not already there, and IBKR does not finish sending one of them within `request_timeout` (10 seconds) while the connection stays up. The journal says `ibkr input held until the link is reconciled: broker orders incomplete: missing executions`, then `ibkr reconcile read again (1 of 3): ...`. Before this was fixed it stopped the adapter with `BrokerOrdersIncomplete` | Sends nothing on the incomplete read: the order is held, with the engine's input kept on disk, and the connection is treated as cut off. It reconciles again from fresh reads (a slow open-order list has the connection made again first, as in the row above), then asks the engine for the same input again and reads IBKR once more; the order goes out once, only after that read is complete, and an order still due is sent, not retired. These cut-offs count with the reconciles in the row above towards the same three in a row; a reconcile that completes in between does not reset the count while the order due is still unread, so a Gateway that never finishes that read stops the adapter after three (`ReconcileIncomplete`, "could not be read in full in 3 reconciles in a row") with nothing sent. Inside the nightly window it waits until the window ends, then does the same. An order released for an earlier day is still retired as before ("A paper day", [paper-trading](paper-trading.md)) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing while it reads again. If it stops: as in the row above; the input left on disk is asked for again when the adapter starts, after its reconcile, and if that read does not end either the start does not fail: the order is held and read again the same way |
| IB Gateway loses IBKR's servers (IBKR's message 1100 or 2110), then its connection closes | The adapter's link status says `connectivity-lost`, then `disconnected` the moment the connection closes; it connects again at once, with growing pauses, and matches everything again before sending. It never waits on a closed connection: while the connection stays open it waits until the later of the scheduled window end and `restore_timeout` after loss, or `restore_timeout` outside a window ("Scheduled interruptions" above). During the nightly retry window it waits until the window ends, then starts a fresh attempt budget ("Nightly Gateway restart" above). Outside it, after `max_connect_attempts` failed tries it stops (`gave up after N attempts`) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing, unless it gives up: `docs/runbooks/gateway-login.md` |
| `ibkr link: IBKR servers lost inside the scheduled window ending HH:MM ZONE; waiting until UTC-DEADLINE` | Keeps the session until 1102 and reconciles, journalling at most hourly; outside a window the five-minute reconnect behavior remains | Nothing while waiting. Review the schedule under "Scheduled interruptions" above |
| `MaintenanceExpired: IBKR connectivity did not return by the end of its scheduled window; a Gateway restart is the remedy` | Closes cleanly with exit 3; the unit is failed and the unit-failure notifier pages (operational). The Gateway healer then restarts the Gateway and starts this adapter, subject to its safety gates and restart limit (docs/manual/server.md, "Gateway healer"). If the loss continues, the reporter can later page “IB Gateway is logged in but IBKR's servers are unreachable”, naming the accounts whose adapters show unresolved loss | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Otherwise read only this Gateway's healer journal. For Boost use `journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`. For the Traditional IRA use `journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. If the healer restarted the Gateway and the adapter is running, nothing is needed. If it stood down, follow the action for its `gateway-heal:` row in server.md's "Gateway healer" table; never restart the Gateway by hand while that row is `login-problem`, `order-busy`, `guard-unreadable` or `owner-stopped`. Waiting longer alone did not recover the observed Saturday outage |
| `ibkr relay did not close at the stop (<the stop>): RelayCloseTimeout: ...` | A step was still in flight 60 seconds after the adapter began to stop. The stop keeps its own reason and exit status, except that a scheduled expiry exits 1 instead of 3, so the Gateway healer leaves it alone ("Scheduled interruptions" above) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Otherwise, with the adapter stopped, read its `.handover` file and look at IBKR for any order it still marks as being handed over. Settle each one first, from "Every stop, and the command that settles it" above. Only then, after `(MaintenanceExpired)`, restart the Gateway: never while any adapter that uses it is running or has a hand-over not yet settled, the state the healer calls `order-busy` (docs/manual/server.md, "Gateway healer"). Then start the adapter |
| `client id 11 still held after our own close; waiting ... for Gateway to remove it` | Retries 326 under the same ID for at most 30 seconds after its own close; a persistent or initial foreign holder still stops with `ClientIdInUse` | Wait for the bounded retry. If it stops, check for another adapter using the ID; never change the ID to bypass the refusal |
| You stop the adapter during a connectivity wait, reconnect backoff or reconciliation pause | SIGTERM interrupts the wait within one second, closes and logs `ibkr adapter stopped on request`, exit 0 | Nothing: the requested stop does not wait for `TimeoutStopSec=60` |
| The Gateway's nightly restart (11:45 PM New York; the Traditional IRA's 11:55 PM) or Sunday re-login (09:00; the Traditional IRA's 09:20) | The link drops and comes back as above. An order IBKR accepted stays at IBKR, and is found again on reconnect | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Approve a phone prompt if one comes. The paper logins have come back by themselves at every restart so far ([server](server.md)) |
| Gateway is down when an order is due | The order is refused before "about to send" and waits; it goes out once the link is back and matched the same New York day, more than 5 minutes before that session's close. From then on the adapter retires it by itself, once the link is back and matched. Both need the adapter running: outside the nightly window it stops after `max_connect_attempts` failed tries ("gave up after N attempts"), and nothing starts it again | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Bring the Gateway back, then start the adapter if it has stopped. Once the order is retired ("its session is over" in the stops table), check IBKR open orders and executions by orderRef before acting, and never approve a fresh run from the retirement message alone ([order lifecycle](order-lifecycle.md)) |
| The adapter's unit failed, and you were paged: a page from the server (title ending `failed`, naming `ti-adapter-boost.service`, or an IRA's `ti-adapter@trad-ira.service`) with the adapter's last journal line as the reason, such as a stop for an incomplete reconciliation | The adapter stops itself on every condition in "Every stop, and the command that settles it" and systemd never restarts it (`Restart=no`); only after exit 3 may the Gateway healer start it. `ti-unit-failed@` sends the notice within a minute to your own ntfy server and the alerts repository, and near a session to your phone through Pushover too (at other times the phone waits: [alerts and dashboard](alerts-and-dashboard.md)), once for this failure (a restart that fails again before the adapter is seen well is the same failure, with a reminder at most once an hour); before this, nothing paged until the reporter's "no engine heartbeat" alert after two sessions. The reporter's firing pages it too if that page did not go, and resolves it once the adapter is no longer failed | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Read the reason on the page, find it in "Every stop, and the command that settles it", run the settling command if it names one, then start the adapter ([paper trading](paper-trading.md), "Starting the adapter"). `journalctl -u ti-adapter-boost` (an IRA's: `journalctl -u ti-adapter@trad-ira`) has the whole reason |
| An IRA adapter's reading shows `settled-cash` unreadable (`ibkr broker snapshot read again ... settled-cash could not be read`), then, if it stays, `SnapshotRefused` | IBKR's `SettledCash` row was invalid: in another currency, restated with another amount, not a number, or inconsistent with BASE; foreign cash also makes the cash totals unreadable. Invalid rows still stop the read. At a start or reconnect, settled cash alone unreadable stops the adapter at once (`ReconcileIncomplete`, "could not be read in full (settled-cash unread; ...)"), outside the nightly retry window; with total cash unreadable too, as with foreign cash, it waits or stops as the balances row below says. An ended download with no settled-cash row is different: the version-6 IRA adapter writes version 7 with settled cash unavailable, which total-cash can use. Version 4 still requires both cash figures | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** As for the balances row below: check in IBKR that the account's base currency is US dollars and that it holds no other currency, then start the adapter again |
| The balances (net liquidation, total cash, Excess Liquidity) could not be read. On 2026-10-25, with the old way of reading them (IBKR's account summary), IB Gateway refused every read after the second on a connection with code 322 ("Maximum number of account summary requests exceeded; desubscribe to previous request first") although each had been cancelled, and the adapter stopped with `SnapshotRefused` | The balances now come from IBKR's account updates, a fresh download each read, so code 322 can no longer stop it ("How the balances are read" above). Each download logs what became of it: `ibkr account values ended`, or a warning `... errored: IBKR code C: IBKR's message` (account numbers shown as `<account>`), `... did not end within 10s`, `... the link to IB Gateway went before it ended`, or `ended; NetLiquidation in EUR` / `ExcessLiquidity missing` / `total-cash unreadable`. At a start or reconnect, outside the nightly retry window, what happens depends on what is unread. Total cash unread, as when IBKR never finishes the download: with no order due the adapter waits and reads again, and with one due it stops after three reads (the row "A reading of positions or cash that stays incomplete" above). Only net liquidation or Excess Liquidity unread: it stops at once (`ReconcileIncomplete`, "could not be read in full"). Later, a download IBKR never finishes drops the link, which is made again and reconciled before anything is sent. A broker snapshot left incomplete is read again after 5, 15 and 30 seconds (`ibkr broker snapshot waits 15s before attempt 3 of 4`), each "read again" line naming the download's outcome. Only then does it stop (`SnapshotRefused`, as in the stops table, with the time the attempts took). A fill during any of these waits starts the reading again. A link lost during a read voids the whole read (positions, orders, executions and balances), even one IB Gateway restores within seconds; the link is reconciled again from fresh reads before anything is sent. If the outage cut the read off before IBKR finished its positions, open orders or account values (answers that carry no request number), the link is dropped and made again first. A late "finished" from the voided read can then never complete the next one | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Read the last `ibkr account values` lines (`journalctl -u ti-adapter-boost`, or `-u ti-adapter@trad-ira` for the Traditional IRA). Code 2101: another program on the same Gateway (TWS, a second API client) asked for this or another account's updates; close it. Code 2100 means IBKR ended this adapter's account-updates subscription; the adapter's own unsubscribe can cause it, and that one is taken and thrown away before the next download starts. Look for another program only when a 2100 fails a download that was under way, or one is known to be running, and then close it. Code 322 should never appear now; if it does, the installed adapter is older than this change, so run `sudo deploy/provision.sh adapter`. "did not end": check IB Gateway is logged in and has IBKR's servers. A balance in another currency, missing, or "total-cash unreadable" (with "cash in EUR" or another currency if the account holds some): check in IBKR that the account's base currency is US dollars and that it holds no cash in another currency (convert it to US dollars). If the adapter is waiting, it goes on by itself once a read is complete. If it stopped, start that account's adapter again (`sudo systemctl start ti-adapter-boost` for Boost, `sudo systemctl start ti-adapter@trad-ira` for the Traditional IRA) |
| The adapter stops mid-send | Stops with "was being handed to the broker" | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** The first row of the stops table |
| `ibkr engine log ... read whole again: it is another file than the one read before`, `... it is shorter than the part read before` or `... its earlier bytes are not the ones read before` | The engine's durable log was replaced, got shorter, or changed in a part the adapter had already read, while the adapter ran. The engine only ever adds to its log, so something else wrote it. The adapter read the whole log again and goes on only if that whole read is one it accepts at start; otherwise it stops with the same "cannot be read" message as at start | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Find out what wrote the log (a restore, a copy, a hand edit). Never edit the log; keep it as evidence and follow `docs/runbooks/durable-log.md` |
| `ibkr engine reply not acted on: the callbacks IB Gateway had queued when the engine's reply came could not all be applied within 1.0s; the engine is asked again`, or `ibkr next input waits: the callbacks IB Gateway had queued could not all be applied within 1.0s` | While the engine decides, the adapter reads IB Gateway's messages in batches: each batch takes at most the messages already queued when it starts, for at most 1 second, and overdue commissions are checked after every batch, so a stream of messages that never lets up cannot hold the wait. The batch after the reply comes is the reply's cut-off: everything IBKR sent during the exchange is applied before the reply is acted on. If that batch cannot finish within its second, the reply is not acted on: the engine connection is closed, and the engine is asked for the same reply again (it answers the same input with the same decision); if it still cannot be settled after the relay's reconnects, the adapter stops as for an engine that does not answer, and the input stays awaiting its reply. After each reply, one more batch is taken before the next input is chosen, so a fill or cancellation IBKR sent meanwhile goes to the engine first; if that batch is cut short, nothing more is sent, in that turn of the loop or a later one, until a batch of the queued messages completes: each try to send takes another bounded batch first. A stop that comes in during a batch is honoured before any further input is sent (ADR 0019: one coherent cutoff) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing if it is rare. If it repeats, IB Gateway is sending messages faster than the adapter can apply them: check the server's load and IB Gateway's log |
| The engine restarts after a crash | On reconnect the adapter asks for its waiting input's reply again and receives the order decided before the crash, once | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Nothing ([re-delivery](redelivery.md)) |
| IBKR refuses the order | Records the refusal with IBKR's reason; the engine reads the order as ended | Read the reason (`journal-query orders`). In paper it is usually an account setting |
| IBKR reports an open order or a trade that names no account: `adapter stopped: AccountNotNamed: IBKR names no account on ...`, and the failed-unit page. Not yet seen from IBKR; its client software allows it | Stops at once and sends nothing more, since the order or trade may be this account's own. Orders already at IBKR keep working, unwatched. Every start stops the same way while IBKR still lists the row: an open order until it fills or is cancelled, a trade until midnight New York. Where several accounts share one login, an unnamed open order can stop each account's adapter | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Find the order or trade in IBKR by the numbers in the message, and see which account it is in. An open order that should not be there: cancel it, then start the adapter. One that should: leave it, and start the adapter once it has ended and IBKR no longer lists it. A trade: start the adapter after midnight New York. If it was this account's, the engine has no record of that fill, so reconcile ([reconciliation](../runbooks/reconciliation.md)). Report it either way: IBKR sending such rows is new evidence |
| IBKR reports a position that names no account: `ibkr positions unreadable: IBKR names no account on a position row: SPY (contract N), so nobody can tell whose it is`. Not yet seen from IBKR | Counts the positions as unread, since the holding may be this account's own: nothing is compared with the engine's book, and nothing is sent or decided on that reading. What happens next is what happens whenever IBKR does not give the positions. **At a start or reconnect, with no order due**, the adapter waits and reads again after 1, 5 and 15 minutes, then every 30, and you are paged after 60 minutes, or at once if a delivery is waiting; **with an order due** it stops after three reads (the row "A reading of positions or cash that stays incomplete" above). **After the close** it stops after four attempts (`SnapshotRefused`). **The extra full snapshot for a margin alarm** is given up and the adapter keeps running. Unlike an order or a trade with no account (the row above), it doesn't stop the adapter at once. A position row that names another account is skipped, as always. Where several accounts share one login, one such row can hold up every account's adapter | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Find the holding in IBKR by the symbol and contract number, and see which account it is in. If the adapter is waiting, it goes on by itself once IBKR names the account; if it stopped, check that IB Gateway is logged in, then start it again. Report it either way: IBKR sending such rows is new evidence |
| `ibkr positions unreadable: two position rows for contract N` | IBKR reported the same contract twice for this account in one read. A fill can change a holding after IBKR ends the positions list, while the adapter is still waiting for account values or open orders. IBKR then sends the updated holding as a second row. Even if the symbols differ, the rows agree or either quantity is zero, the adapter discards the whole positions list. It uses none of those holdings for reconciliation or sell sizing. The same waits and stops apply as for a position with no account (row above). | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** If this happens once, no action is needed. The message clears on the next complete read in which IBKR lists each contract once. If the message repeats read after read for the same contract, check the holding by contract number in IBKR and report it as new evidence. If the adapter stopped, check IB Gateway is logged in before restarting the adapter. |
| A sell order the program did not send (a sale you placed by hand) is working | The broker snapshot lists it among the open orders, and the reading after the close cannot stand for the close while it works (any decision due is withheld); at the adapter's next start or reconnect it stops on it ("no order the engine released explains"). The engine counts it as being sold, and the joint account's sale back to 98% is withheld (`unknown-working-sell`, CONTAINMENT REQUIRED) | **While this account's Gateway has an open IBKR-unreachable notice, start or restart nothing by hand and tell the developer; stopping a program, cancelling an order and other containment still apply.** Follow the steps of "Selling by hand safely" in [states-and-kill-switch](states-and-kill-switch.md), in their order: stop the adapter, then the engine, before you cancel or settle the order and confirm nothing is working. Whether it filled or was cancelled, start again only as a fresh run whose approval states the holdings and cash as they are now (step 6), never a resume. If any of it filled, the engine's book is wrong even if you sell nothing more. Do not trade by hand while a program order is working |

## What backs this

- ADR 0025 (the adapter, its points 3 to 6 and its amendments of 2026-10-16
  and 2026-10-18 on `ibapi`), ADR 0027 (journal before send, re-delivery on
  request), ADR 0022 (what IBKR's reports become), ADR 0026, points 2, 3
  and 8 (the order, the limits, one client ID per engine), ADR 0019
  (unreadable is never zero), and ADR 0019, ADR 0025 point 5 and ADR 0026
  point 1 as amended 2026-10-18 (the reading after the close stands for the
  close; the mark is the official close).
- `adapter/ibkr/README.md` lists every module's rules.
- Tests in `adapter/ibkr/tests/`: `test_config.py`, `test_connection.py`,
  `test_account.py`, `test_snapshot.py`, `test_book_basis.py`, `test_post_close.py`,
  `test_delivery.py`, `test_orders.py`,
  `test_sender.py`, `test_order_id_mark.py`, `test_relay.py`, `test_paper.py`,
  `test_real_client.py`, `test_loop.py`, `test_engine_client.py`,
  `test_engine_log.py`, `test_ibapi_pin.py`, `test_limits.py`,
  `test_maintenance.py`, `test_incomplete_read.py`, `test_urgent_snapshot.py`,
  `test_cli.py` and
  `test_rehearsal.py`, all against the stand-in gateway (and, for the
  engine's side, a stand-in engine; the rehearsal runs the real one). The tests named
  row by row are in [paper trading](paper-trading.md), "The tests", and
  [re-delivery](redelivery.md), "The tests".
- The whole open-order list, against the stand-in gateway sending the list
  in parts, sending its unasked list and end-of-list mark after the
  connection is made (before or after the adapter's first request), with
  or without that mark, or sending an earlier list's orders and end late;
  two reads of the list that disagree, then agree, or disagree three
  times; two reads cut short the same way, a link one list behind, open
  orders still arriving at 10 seconds, and an empty list that ends cleanly
  costing the next read no wait:
  `test_orders.py` (`WholeOpenOrderListTests`,
  `SettledOpenOrderListTests`, among them
  `test_two_reads_cut_short_the_same_way_never_settle`,
  `test_a_link_one_list_behind_is_resynced_and_the_next_read_is_current`,
  `test_open_orders_still_arriving_at_ten_seconds_drop_the_link_however_short_the_last_gap` and
  `test_the_relays_read_after_an_empty_list_that_ended_cleanly_does_not_wait_for_quiet`),
  `test_snapshot.py`
  (`test_the_end_gateway_volunteers_on_a_reconnect_does_not_cut_the_order_list_short`)
  and `test_loop.py`
  (`test_a_reconnect_with_an_order_working_reads_ibkrs_whole_list_and_stays_reconciled`,
  `test_the_start_reads_the_open_orders_again_until_two_reads_agree`,
  `test_open_order_reads_that_disagree_three_times_leave_the_link_not_reconciled`,
  `test_an_account_read_that_never_agrees_with_the_settled_reads_leaves_the_link_not_reconciled`,
  `test_an_order_that_finishes_between_reads_on_a_healthy_link_still_settles`,
  `test_open_orders_never_quiet_during_the_starts_reconcile_reconnect_and_reconcile_the_new_link`,
  `test_open_orders_never_quiet_during_a_reconnects_reconcile_reconnect_and_never_end_the_adapter`).
  A connection that closes, or an error that ends a connection, while the
  adapter takes Gateway's unasked list: `test_connection.py`
  (`test_a_close_while_connect_takes_the_volunteered_list_fails_the_connect`,
  `test_a_fatal_error_while_connect_takes_the_volunteered_list_fails_the_connect`,
  `test_an_order_level_code_while_connect_takes_the_volunteered_list_is_kept_and_the_connect_stands`,
  `test_a_close_while_connect_takes_the_volunteered_list_is_retried_with_backoff`).
  A lost connection to IBKR's servers followed by a closed connection:
  `test_connection.py`
  (`test_connectivity_lost_then_a_socket_close_is_reported_and_reconnected_within_restore_timeout`
  and its neighbours).
- No automated test runs against IBKR's real paper servers, though the
  adapter has traded on them since 2026-11-20. So no test shows whether IB
  Gateway always sends its unasked end-of-list mark within the adapter's wait
  as a session starts. The guarantee is the two agreeing reads and the quiet wait
  after each, not the wait at connect.
