# journal-query: asking a run what happened

## What it does and why it exists

`journal-query` reads the journals a run left behind and answers questions
about them in tables: which orders were planned, released and refused; which
fills the log records, at what quantity, price and commission; what you held after
each fill; how much commission you paid per instrument per year; and when the
engine refused something or went degraded or halted.

It exists so you do not have to read raw files to find out what your system
did. It only reads. It never changes a journal and never talks to the engine
or the broker.

## What a journal is

A journal is the engine's logbook for one run: one line per event, in order,
under a header naming the configuration the run used. Each line carries a
fingerprint (a hash) built from the line before it, so changing or removing
any line in the middle breaks every fingerprint after it. That makes an edited
journal detectable (ADR 0017). A fingerprint must match exactly, capital
and small letters included. The tool checks the fingerprints before it
reports anything.

## Running it

On the server it is installed in `/opt/trend-investing/bin` and linked into
`/usr/local/bin`. Each `sudo ti-release <tag>` updates it with the other
programs that never trade, while the engine keeps its build until an approved
fresh run ([server](server.md), "Installing the engine is a separate owner
step"). So it is often newer than the engine that wrote the log. That is
normal: it still reads the older record versions listed under "What it reads"
below. The logs belong to the engine's user, so run it as that user:

```
sudo -u ti-trader journal-query <report> [flags] /var/lib/trend-investing/engines/<instance>/<run>.log
```

Each run leaves two files in `/var/lib/trend-investing/engines/<instance>/`:
`<run>.log`, the durable log written as it goes, and `<run>.journal`, the
journal written when it stops. Name one of them, not both (below). The log
can be read while the engine is still running.

On the Mac, from the repository root:

```
go run ./cmd/journal-query <report> [flags] <journal> [<journal> ...]
```

The table lists what each report covers. Files containing a refusal mark,
even a damaged one, show [only locations and fixed labels](#refused-reports)
in place of recorded values.

| Report | Answers |
| --- | --- |
| `orders` | orders planned, released and refused, trades skipped (sized but not ordered), order lifecycle changes, and orders retired without being sent |
| `fills` | fill reports with quantity (negative for a sell), price, commission, client order ID, execution ID and engine response |
| `refusals` | refused orders, withheld sales back to 98%, engine-state changes (degraded, halted), and each fill, order status, retirement, clearance, broker snapshot or reconciliation the engine marked refused (`report-refused`) |
| `totals` | fills, shares bought and sold, and commission per instrument per year, plus a TOTAL row (per account when the selection contains fractional records) |
| `positions` | the holding after each fill, rebuilt from the fills; a recorded symbol change moves the holding to the new id, a split and its cash in lieu move it as the engine does, and a Turtle delisting closes it (below) |
| `reconcile` | whether the fills agree with the account snapshots recorded in the journal; it fails, rather than report a clean result, when the log is empty or has a torn (uncommitted) tail, any journal compared nothing, fills came after an account's last snapshot (`-allow-trailing-fills` accepts those), or the selection holds a fill the engine refused, which it never reconciles. This is not the engine's morning reconciliation; the [glossary](glossary.md) ("Reconciled, reconciliation") tells the three apart |
| `operator` | your own instructions the engine recorded: kill switches and rebalance clearances, with who recorded them and the detail they gave, and run approvals, with the approver, the previous log (or `first run, no previous log`), the latch or an IRA's rebalance in progress, the incident cleared or carried, and any starting book stated. It shows requested actions, including refused instructions. A clearance the engine marked refused (from rules 1.43.0) reads `refused, not cleared` ([Refused reports](#refused-reports)). Beyond that it gives no acceptance verdict or effective switch state and omits acknowledgements ([Checking the switch](operator.md#checking-the-switch)) |

Flags, all optional: `-account A1`, `-instrument AAA`, `-from 2026-01-01`,
`-to 2026-12-31` (UTC dates, both ends inclusive of the whole day) and
`-format text|csv|json` (default `text`); `reconcile` also takes `-allow-trailing-fills` and `-final-hash <hex>` (the `artefacts.final_record_hash` of a retired backtest's run registry entry, kept at the `turtle-final` tag; checked against that run's end-of-run journal, for exactly one journal; a durable log, a mismatch or an empty value exits 1 and nothing is printed). You can name several journals. The
`orders`, `fills`, `refusals`, `positions`, `reconcile` and `operator`
reports show the source journal in the first column; `totals` combines all selected journals.

In the default text table, headers and cells show every character that is
not printable (control and Unicode format characters among them) and any
invalid UTF-8 as visible escapes. A tab appears as `\t`, a newline as `\n`, a
carriage return as `\r` and Escape as `\x1b`. A literal backslash appears as
`\\`, so you can tell a typed `\n` from a line break. This keeps each record
on one line even when an operator's detail spans several lines.

The text table aligns each column up to 64 characters wide after escaping,
counting each Unicode character once. A longer value overflows its column in
full, with two spaces before the next column. A character a terminal shows
double-width (some Chinese or Japanese text, emoji) or as an accent on the
one before it can shift the later columns of its row. CSV and JSON encode the original cell values using their own quoting
rules.

Every view reads both whole-share and fractional journals.
For `positions`, `totals` and `reconcile`, legacy whole-share records are
upcast to ticks with overflow checked when that account later declares the
fractional scale (ADR 0026 D7-F). These views refuse negative legacy holdings
during upcast, a fractional record followed by a whole-share record within one
run's journal, or two different nonzero scales. Only files without marks can
name the account in an error. Each run's journal is judged on its own.
For example, two runs of one account that each cut over, or a
whole-share run named beside a fractional one, aggregate at the account's
declared scale. They validate the entire supplied history before applying
filters; narrowing a filter cannot bypass a refusal.
Unsupported numeric scales are refused even on records otherwise skipped.
When all files are unmarked, a whole-share selection in `totals` keeps
its combined TOTAL, and a fractional selection includes a zero TOTAL for each
selected known account even when no fill matches. Account snapshots declare
account-wide units, including for an instrument with no selected fills.

Name one file per run. A run resumed from a crash writes a new log that begins
with every record of the log it resumed, and a second copy of a journal holds
all of its records again, so naming either pair would count that history twice.
The tool refuses such files and names the two that overlap. It decides this
from the history, not from a record that merely looks alike: two files are the
same history when, over the sequence numbers both hold, every record is
identical (same sequence, id, type, payload, event time, recorded time,
strategy version and configuration) and at least one of them is not the
configuration record. The configuration record is ignored because independent
runs of one configuration all start with the same one. Independent runs of the
same configuration, even over overlapping dates, can therefore be named
together.

## Example questions

All examples use made-up numbers.

How much commission did I pay on each instrument each year?

```
$ journal-query totals trading.jsonl
instrument  year  fills  bought  sold  commission
AAA         2025  2      150     0     1.50
AAA         2026  1      0       150   1.50
BBB         2025  1      200     0     2.00
BBB         2026  1      0       200   2.00
TOTAL       all   5      350     350   7.00
```

What happened to BBB in one period?

```
$ journal-query fills -instrument BBB -from 2025-06-01 -to 2026-12-31 trading.jsonl
```

**Which trades did the engine accept for this order?**

For a file with a mark, read the IDs and quantities privately at the file
lines shown by `orders` and `fills`. Otherwise, take `client_order_id` from
the `released` note in `orders`. Match it to the
order reference at IBKR. In `fills`, match that same `client_order_id` and
each `fill_id` (IBKR's execution ID). Compare the shares for every execution
and check IBKR's open orders. Read the `engine` column.

- `accepted` means the engine accepted the report. Count each execution ID
  once for that order. A repeated accepted report appears once.
- `refused` means the engine marked this report as refused. Use the line in
  the `journal` column to find the report in the private file
  ([Refused reports](#refused-reports)). A refused report has its own row even if the same execution
  arrived again. IBKR may have made the trade. Rules 1.43.0 also used this
  mark when the engine counted a report and then failed
  ([engine](engine.md#a-report-counted-before-the-engine-failed)).
- `not recorded` means the log cannot establish acceptance. Boost and
  Momentum first recorded refusals in rules 1.43.0. Earlier or unreadable
  rules give no assurance. If a refusal cannot be paired with its input,
  all unmarked fills in that file show `not recorded`. Turtle fills have no
  client order ID (`-`) and no recorded outcome.

Only count `accepted` rows. Never clear an order while either ID or any
execution is in doubt. `totals`, `positions` and `reconcile` leave out every
fill the engine marked refused, as the engine's own book does, and count a
valid delivery of the same execution, before or after the refused one, once.
IBKR may still have made a refused trade, and no snapshot in the log can say
which refused execution it covers, so `reconcile` does not reconcile refused
fills: when the selection holds any, it prints the table of what it compared
and exits with status 1 and `N fill(s) the engine refused are not
reconciled`, wherever they fall and whatever account they name (an
`-account` selection keeps a refused fill naming another account; `-from`
and `-to` keep one when either the time it states or the time it was
recorded is in range, since a late report states an earlier time), and
`-allow-trailing-fills` does not accept them. With several journals it
counts every journal's refused fills, and the fills after a journal's last
snapshot, even in a journal that compared nothing. When a journal compared
nothing, it says that too, after the table of the others. The failure holds for any selection holding a
refused fill, even one whose execution was later redelivered and accepted:
nothing in the log marks a refusal as checked. Check each one against IBKR's
own trade records; once checked, narrow the selection past it (`-from`,
`-to` or `-instrument`) to reconcile the rest. On a rules 1.43.0 log a marked fill may
have been one the engine counted and then failed on, so these figures can be
short by it: compare with IBKR. On logs before rules 1.43.0, which mark
nothing, they count every recorded fill. They cannot settle that question
either.

**Every report, including `fills`, refuses the whole file** in either of
these cases, even when a filter would hide the record.

- A target-weight `execution.fill` (version 5 or 6) is recorded as a
  `decision` in a file that otherwise verifies. The error identifies the
  fill's line, even if the file has no refusal marks. A decision cannot
  supply a second copy of a refused trade. A record whose kind is neither
  `input` nor `decision`, or states none, fails the file's verification
  first and never reaches this check: an end-of-run journal gives
  `refused, the journal does not verify` with no line, and a durable log
  `refused, the durable log does not verify`, at the damaged line where
  it can be located.
- A refusal mark is grouped with an input other than a fill, order status,
  retirement, rebalance clearance, broker snapshot or reconciliation. The
  [engine](engine.md#a-venue-report-the-engine-refuses) marks the last two
  from rules 1.46.0. The error identifies the mark's line and the input's line.

Both errors give only file locations and a fixed explanation. Keep the
file unchanged and inspect those lines privately.

Every report but `fills` refuses a file holding a refusal mark it cannot pair
with its report (`the engine's refusal mark cannot be paired with its report`):
a mark naming another input, or whose envelope names no causing input or
another (the engine always records the input it follows),
two marks on one input, a mark with no reason, a mark with any field its
version does not declare (exactly `input_id`, `input_type` and `reason`, and
`outcome` at version 2, in that letter case) or stating one twice, or one
recorded as an input. The diagnostic locates the mark and, for a decision
that follows an input, the preceding input. It cannot establish whether the
engine counted the report.

If the records otherwise pass validation, `fills` still lists the file. Every fill's
values are withheld. Unmarked fills and fills beside damaged marks show
`not recorded`. A separate, correctly paired refusal still shows `refused`.
If the file also holds a version 2 mark, `fills` refuses it too. Damage takes
precedence over a processing failure. Only a single failure paired with its
own report says the engine counted it.

Every view still rejects an invalid payload it reads, even a refused fill
of zero shares. In a marked file the error gives the line and a fixed
explanation, such as `line 2: invalid record payload (withheld)`.

`refusals` lists each paired refusal as `report-refused`. Use its file line
to read the original report privately ([Refused reports](#refused-reports)).
A refused broker snapshot or reconciliation [stops the engine](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation).
Neither the engine nor the adapter will start on that log.
Under `-account`, `refusals` lists a refused broker snapshot or
reconciliation by the `account_id` its input names, even when the rest of
that input is invalid, and never as the journal's own account. When the
account cannot be read for certain (the input states no `account_id`,
states it twice in any letter case, or states it as anything but a
non-empty string), the row is kept under every `-account` filter, since it
may be any account's. Either way its account cell still reads
`(withheld)`, so read the account from the file's own line.

Why was an order not sent, and did the engine change state?

```
$ journal-query refusals -instrument BBB orders.jsonl
journal      seq  time        account  instrument  event         reason                          detail
orders.jsonl 5    2026-03-02  A1       BBB         refused       order-size                      over-limit
orders.jsonl 6    2026-03-02  A1       BBB         engine-state  degraded:risk-limit-breached    breach
```

Is one of the program's sells still working?

`orders` cannot say on its own. It lists what the program planned
(`planned`), released (`released`, with `send=true` when it was to be
sent) and refused (`refused`), and each report IBKR sent back on an order
(`lifecycle-` and one of the four statuses of
[order lifecycle](order-lifecycle.md): `lifecycle-submitted`,
`lifecycle-cancel-pending`, `lifecycle-canceled` or `lifecycle-invalid`), and
a dry-run engine's own report on an order it never sent
(`synthetic-lifecycle-canceled`, below), each order retired without being
sent (`retired`, below), and each trade the program sized
but did not order (`skipped`, below). It prints no `working` or `pending` value, and it never shows an order you
placed by hand. A released sell has ended in the log when it shows a
`lifecycle-canceled`, `lifecycle-invalid` or `retired` row, or the
`accepted` executions in `fills` for that ID cover the full quantity. A
status or retirement the engine refused shows as
`engine-refused-lifecycle` or `engine-refused-retired`. To check the status
or match the order, read the indicated file line privately
([Refused reports](#refused-reports)). From rules 1.44.0 it changed nothing, so
the order keeps the state it had before. An order not yet ended stays
unfinished; one already ended (a late cancellation after a complete fill,
say) stays ended
([engine](engine.md#a-venue-report-the-engine-refuses)). On a rules 1.43.0
log the same mark may be a report the engine counted and then failed on (a
retirement, say), so such a row does not establish the order's state there:
check the order at IBKR. On logs before rules
1.43.0 nothing is marked, so an end row there is what was recorded, not
proof the engine accepted it. `lifecycle-cancel-pending` may still fill. And with the adapter
stopped, nothing IBKR does reaches the journal. So the check before any sale
by hand is IBKR's own list of open orders, in its app; use `orders` to see
which sells the program released and what IBKR last said of them
([states-and-kill-switch](states-and-kill-switch.md), "Selling by hand
safely").

```
$ journal-query orders -instrument SPY boost.log
journal   seq  time        account  instrument  event                     side  quantity  price  note
boost.log 41   2026-03-02  joint    SPY         planned                   sell  54        85.50  incident-1
boost.log 42   2026-03-02  joint    SPY         released                  sell  54        85.50  mode=live,send=true,client_order_id=tw-1f2e3d4c5b6a79880a1b2c3d
boost.log 43   2026-03-02  joint    SPY         lifecycle-submitted       sell  54        85.50  tw-1f2e3d4c5b6a79880a1b2c3d
boost.log 47   2026-03-02  joint    SPY         lifecycle-canceled        sell  54        85.50  tw-1f2e3d4c5b6a79880a1b2c3d
```

Why does a released order have nothing from IBKR after it?

It may have been retired: the adapter never sent it, because its day ended
first (`session over`), or you retired it because IBKR could never accept it
(`owner retired`). `orders` then lists it as `retired`, after its release,
with the order's side, quantity and limit price. The note gives its client
order ID, the recorded reason, who retired it, when (UTC), and the detail
recorded with it. Nothing was sent, so nothing was filled. If a `lifecycle-`
row or a fill also names that order, IBKR did receive it and the retirement
was wrong: the program refuses the contradiction and stops
([order lifecycle](order-lifecycle.md)). A released order that was to be sent
(`send=true`) and has no row after it is not known to have ended: check
IBKR's list.

```
$ journal-query orders -instrument BBB ira.log
journal  seq  time        account  instrument  event     side  quantity  price  note
ira.log  21   2026-03-02  A1       BBB         planned   sell  40        80.00  targets-decided:A1:2026-03-02T21:00:00Z
ira.log  22   2026-03-02  A1       BBB         released  sell  40        80.00  mode=paper,send=true,client_order_id=tw-2a3b4c5d6e7f8091a2b3c4d5
ira.log  23   2026-03-03  A1       BBB         retired   sell  40        80.00  tw-2a3b4c5d6e7f8091a2b3c4d5: session over, by adapter at 2026-03-03T21:05:00Z: order tw-2a3b4c5d6e7f8091a2b3c4d5 was released for the session of 2026-03-03 and reached the sender at 16:05:00 New York, at or after its session's 16:00 close; its session is over, so it is never sent (docs/manual/order-lifecycle.md)
```

Do my fills explain the positions the broker reported?

```
$ journal-query reconcile positions.jsonl
journal          seq  time        account  instrument  fills  snapshot  status
positions.jsonl  5    2026-01-10  A1       AAA         120    120       ok
positions.jsonl  5    2026-01-10  A1       BBB         10     10        ok
positions.jsonl  7    2026-01-20  A1       AAA         0      20        DISAGREES
positions.jsonl  7    2026-01-20  A1       BBB         10     10        ok
1 disagreement(s) between the fills and the account snapshots
```

Which trades did the program size but not order?

`orders` lists each as `skipped`: the side, a quantity of 0 (nothing was
ordered), the price the trade was sized at, and in the note the reason
(`below-one-share`, `scaled-below-one-share`, `below-increment`,
`scaled-below-increment` or `held-by-working-sells`,
explained in [momentum minimum lot](momentum-minimum-lot.md)) and the
shares the rule asked for, to at most six decimals; a smaller size is shown in scientific notation.
A trade in the fractional shape (the Traditional IRA's `below-increment` and
`scaled-below-increment`) states the money it was worth and the account's
increment, not a number of shares, so the note shows that money, labelled
`value`, and the increment, as `value 12.50 (increment 1 share) wanted`; never
"0 shares". Money in whole cents shows two decimals; any other amount keeps
every recorded digit (`value 12.345 (increment 1 share) wanted`). For
`scaled-below-increment` the amount is the one before the budget scaled it
(`value 1500.00 before scaling to the budget (increment 1 share) wanted`). A
`held-by-working-sells` skip in the Traditional IRA is also a fractional
record and reads the same way. If the record names no increment, the value is
shown alone.

```
$ journal-query orders -instrument BBB ira.log
journal  seq  time        account  instrument  event    side  quantity  price  note
ira.log  12   2026-03-02  A1       BBB         skipped  buy   0         80.00  below-one-share: 0.4 shares wanted
```

For a spreadsheet or another program, add `-format csv` or `-format json`.
Both carry the same figures as the text table.

### How `positions` and `reconcile` work

An account's first snapshot is its starting point (its baseline). Each fill
then moves the position: entries, adds and buys buy; stops, exits and sells
sell. A Turtle fill's `kind` is entry, add, stop or exit; a target-weight
(Boost or momentum IRA) fill's `kind` is its side, buy or sell. At every
later snapshot the tool compares the position the fills imply with the one
the snapshot reports, instrument by instrument, and lists every comparison,
not only the failures. A later snapshot of an account holding nothing, after a baseline holding nothing, is still a comparison (one row, instrument `-`, 0 against 0). Fills recorded after an account's last snapshot are not yet checked against anything: `reconcile` prints the table and then exits with status 1 and `N fills not yet covered by a snapshot`, unless you give `-allow-trailing-fills` (when any journal compared nothing, this one included, see "compared nothing" below). After a comparison the snapshot becomes the new
starting point, so one mismatch is reported once and not repeated.

A split moves the position the way the engine counts that account's
shares, and only once:

- A Turtle account counts the engine's split-adjusted shares (ADR 0004, as
  amended), so the split itself moves nothing. When the broker paid cash for
  a fraction of a share, the engine recorded a cash-in-lieu decision
  (`strategy.campaign.cash-in-lieu`, ADR 0023); `positions` shows it as a
  `cash-in-lieu` row taking the shares lost off the holding. The rebuilt
  holding must be the decision's own "before" figure, as the engine's
  simulated account requires, so a second copy of one decision is refused
  rather than taken off twice. A holding of 100 that loses 1 share and then
  exits 99 is 0, and a snapshot of nothing agrees.
- A target-weight account (Boost or the IRAs) counts the broker's own
  shares, so the split (`market.corporate-action`, kind `split`) converts the
  holding at its ratio, rounded down to whole shares, exactly as the
  engine's morning reconciliation does: 11 shares split 3 for 2 are 16, and
  the half share was paid as cash. `positions` shows a `split` row. A
  fractional account's split that would leave more than four decimal places
  is refused. A split dated before the snapshot the position was last taken
  from is already in that snapshot, so it is not applied again, exactly as
  the engine's reconciliation leaves out a change dated before its book; a
  split recorded late in the journal therefore does not count twice.

A delisting closes a Turtle holding with no fill. When an instrument stops
trading, the engine closes its Campaign at the last close and records a
Delisting Exit (`strategy.campaign.exited` with reason `delisting`, ADR
0009); the engine's simulated account then holds none of it. `positions`
shows a `delisting` row taking the whole holding off, so an entry of 100
followed by a delisting is 0, and a snapshot of nothing agrees. Only the
retired Turtle reducer recorded a Delisting Exit (ADR 0029): Boost and the
IRAs never record one. Exits for any other reason
follow the fill that closed the holding, so they move nothing more. A
Campaign exits once: a second copy of its Delisting Exit closes nothing,
and a second Delisting Exit of the same Campaign stating different
figures is refused. Like a
split, a delisting dated before the snapshot the position was last taken
from is already in it and is not applied again, and one recorded after the
account's last snapshot counts toward `N fills not yet covered by a
snapshot`.

An account is Turtle when the journal holds its Turtle fills, cash-in-lieu
decisions, Delisting Exits or stop-order changes, and target-weight when it holds any of its
target-weight records: fills, planned, released, refused, skipped, withheld or
retired orders, or limit-order changes. A split of a holding in an account the journal
shows as neither, or as both, is refused by record rather than guessed. A
corporate action recorded twice under one id is applied once, whatever
offset its time was written in. A split or cash in lieu recorded after an
account's last snapshot counts toward `N fills not yet covered by a
snapshot`, like a fill: it changed the position and nothing has checked it.

Turtle fills do not name an account. They are counted toward the journal's
account when the journal's records name exactly one account, counting every
record that names one (a target-weight fill included) except a report the
engine marked refused ([Refused reports](#refused-reports)): the engine
refuses one for naming another account, which does not make that account
the journal's. In a file with a refusal mark every account cell reads
`(withheld)`, so read the attribution from the file's own lines. `fills -account` still
selects a refused report by the account it names. Target-weight fills
name their own account.

For a target-weight account's limit orders, an `orders` lifecycle row shows
the order's side, its limit price and, in `note`, its client order id; a
Turtle stop order's row shows its stop price and its tag. A dry-run engine's
own synthetic report on an order it never sent (versions 3 and 5, see `engine.md`)
shows as `synthetic-lifecycle-canceled`; it is never an execution, so it
adds nothing to `fills`, `totals` or `positions`.

A `planned` row's `note` is the order's tag. For a sale back to 98% the table
does not show how the quantity was calculated. That is recorded only in the
`sale` field of the `strategy.order.planned` record in the log (the snapshot
it was sized from, the working sells, and the share limits). Verify the log
with `journal-query orders` first: a log it refuses is not evidence, and only
its committed groups count (an uncommitted tail a crash leaves is not part of
the record). Then take the sale's client order id from its `released` row
(its `note` reads `client_order_id=...`; a `planned` row's `note` is only the
tag) and read just that order's planned record, for example on the server
`sudo -u ti-trader grep '"strategy.order.planned"' <durable log> | grep '<client order id>'`.
A sale the risk gate refused has no `released` row, so no client order id in
the table, no lifecycle rows and nothing at IBKR: find its planned records
by its tag and instrument instead. A sale retired and planned again keeps
its tag, with a new client order id each time, so take the last planned
record before the `refused` row. For a released sale, match the record to
the lifecycle rows and to the order reference at IBKR.

## What can go wrong, and what the tool does

The tool prints its error on one line and exits with status 1. It prints no
table when it refuses, except that `reconcile` prints its table before it
reports disagreements, refused fills or fills no snapshot covers yet
(unless a journal compared nothing: see that error below).
Examples that quote record values apply only to files without marks.
Verification errors omit file contents even if the reader could not
determine whether the file contains a mark.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `usage: journal-query <orders\|fills\|refusals\|totals\|positions\|reconcile\|operator> [flags] journal [journal ...]` | Nothing named: no report given. | Name a report first. |
| `unknown report "..."` | Refuses before reading any file. | Use one of the seven reports above. |
| `flag provided but not defined: -...`, followed by the list of flags | Refuses before reading any file. | Use `-account`, `-instrument`, `-from`, `-to`, `-format` or (for `reconcile`) `-allow-trailing-fills` or `-final-hash`. |
| `name at least one journal to query` | Refuses. | Name a log or journal after the flags. |
| `format "..." is not text, csv or json` | Refuses before reading any file. | Use one of those. |
| `from "..." is not a YYYY-MM-DD date` (or `to`), or `the range runs backwards: from ... is after to ...` | Refuses before reading any file. | Write dates as `2026-01-31`, the earlier one first. |
| `open ...: no such file or directory` or `permission denied` | Stops with the operating system's error; prints nothing. | Check the path. On the server, run it as `sudo -u ti-trader`. |
| `...: refused, the hash chain does not verify: ... broken at record N` | The journal was edited, damaged or had a line removed in the middle. The file is refused whole, and with several files the whole query is refused, so you never read a partial answer. Dropping lines from the very end is not detectable by the chain alone (ADR 0017). For an end-of-run journal, giving the run's final record hash, if you have it recorded outside the journal, with `-final-hash` covers end truncation; without it, only the record chain is verified. For a durable log, `-final-hash` is refused, and journal-query does not detect a durable log that lost whole committed groups from its end: the engine's own chain of runs is the protection against that. | Keep the file as evidence; never edit it. Use the run's other file (log or journal) and compare. |
| `...: refused, the journal does not verify` | The journal's header or a line cannot be read (not a chain break). | As above. |
| `...: refused, the durable log cannot be read: ...` or `...: read: ...` | Reading the file failed (a disk fault, say), which is not damage: once the file has been recognised as a durable log from its first 64 KiB and its streaming recovery has begun, the first form. A fault within the first 64 KiB of any file, in an end-of-run journal, or in a file whose first line runs past 64 KiB (read whole: [What backs it](#what-backs-it)) gives the second. Only an end-of-file signal on its own ends the read. The tool refuses a file if that signal comes with a fault or if 100 consecutive reads return neither data nor an error (`multiple Read calls return no data or error`). This applies both during and after the first 64 KiB, for either file format. If a read returns a fault along with a malformed line, the tool reports the read fault. A file that cannot be opened at all (missing, no permission) gives the system's own message instead. The cause after the colon is the system's error, never recorded content. | Fix the disk or the copy and run the query again; keep the file as evidence. |
| `...: refused, the durable log does not verify` | A durable log (the engine's crash-safe log, ADR 0027) is damaged, not merely torn, and is refused whole. Only committed groups are ever reported: the uncommitted tail a crash can leave is left out silently. | Keep it as evidence; see `docs/runbooks/durable-log.md`, "An unrecoverable log". |
| `... and ... overlap: over the sequences both hold they record the same history ...` | Refuses: a resumed run's log begins with every record of the log it resumed, and a second copy of a journal holds all its records again, so naming both would count that history twice. | Name one file per run ("Running it"). |
| `...: record N: ... at schema version V, which this build does not read (it reads [...])` | Refuses a record from a newer or older build rather than guess at a figure. | Your `journal-query` is older than the engine that wrote the file. That can happen with an old copy on the Mac, or on the server after a rollback of the other programs. On the server, `ti-release --status` shows both builds. Use a `journal-query` from the engine's commit or a later one. |
| `...: record N: ...` naming a value (a fill with a negative quantity or an unknown kind, say) | The chain only proves the file was not altered, so each record's values are checked too; the file is refused before any figure is printed. | Keep the file; open an issue with the record named. |
| `...: record N: fill "..." conflicts with record M, which used the same fill id differently` | Refuses. The same fill id with the same execution (an absent and an empty unit list are the same, and one instant is the same in any UTC offset) is one execution, counted once; with different content it is a conflict. | Open an issue with both records. |
| `...: record N: the fill cannot be attributed to an account: the journal names K accounts and a fill names none` | `positions` and `reconcile` refuse rather than guess which account a Turtle fill belongs to. | Nothing for Boost or the IRAs: their fills name their account. |
| `...: record N: the split of AAA cannot be applied to account "A1": the journal does not show whether its position is counted in the engine's split-adjusted shares or the broker's own ...` | `positions` and `reconcile` refuse rather than guess what a split did to that holding ("How `positions` and `reconcile` work"). | Name the run's whole journal (its fills and orders say which way the account counts). If it still refuses, compare with IBKR (`docs/runbooks/reconciliation.md`) and open an issue with the record named. |
| `...: record N: the cash in lieu of campaign "..." expects a position of X in AAA, but the rebuilt position is Y (ADR 0023)` | `positions` and `reconcile` refuse: the decision was made against a holding the fills do not rebuild, or it is a second copy of one decision. | Keep the file; open an issue with the record named. |
| `...: record N: the delisting exit cannot be attributed to an account: the journal names K accounts and the exit names none` | `positions` and `reconcile` refuse rather than guess which account a Turtle Delisting Exit closed. | Name only the Turtle run's own journal. |
| `...: record N: the delisting exit of campaign "..." conflicts with record M, which closed the same campaign differently` | Refuses: one Campaign recorded closing twice in different ways. | Keep the file; open an issue with both records. |
| `...: record N: corporate action "..." conflicts with record M, which used the same id for another split` | Refuses: one corporate action id stating two different splits. | Keep the file; open an issue with both records. |
| `...: record N: the fill takes ... past the largest position that can be reported (int64 overflow)` (or a rename that overflows) | Refuses rather than print a wrong figure. | Open an issue: no real position is that large. |
| `reconcile refused: ... holds no committed record`, `... ends after record N (byte B), followed by K bytes not committed (yet): if the engine is still writing, read it again once it has finished; otherwise the log was cut short`, or `... records input (...) after the run was stopped ...` | `reconcile` prints no table. A log with nothing committed, a log whose last group was never committed (a crash, or read while the engine was mid-write) or a journal or log with input after the adapter recorded that the run stopped (a delisting, say) cannot stand as the whole run, so comparing it would pass for a check it was not. The other reports still read what is committed. | A live engine mid-append shows the same state: read it again once the engine has finished writing, or use the run's other file. If it stays cut short, keep it as evidence and treat the run as unreconciled; compare with IBKR (`docs/runbooks/reconciliation.md`). |
| `reconcile compared nothing in <journal>: no account snapshot after the baseline met the selection ...` | Exits with status 1: no fill in that journal was checked against any broker figure, which is not a pass. With several journals, one that compares nothing fails the whole run; it prints no table unless the selection also holds a disagreement or a refused fill, when it prints the other journals' table and states those too. With neither, it still states how many fills after the last snapshot of the journals that did compare no snapshot covered, unless `-allow-trailing-fills` accepts them. | Widen `-account`, `-instrument`, `-from` and `-to`, or name only journals that hold a snapshot after the account's first. Before the first snapshot after the baseline (a first paper order, say) this is the expected result: it is no evidence yet. |
| `...: the end-of-run journal's final record hash is ... but the registry recorded ..., so this is not the registered run's complete end-of-run journal` | With `-final-hash`: the journal does not end on the hash the run registry recorded, so it is another run's file or has lost records from its end. Exits 1, prints no table. | Find the registered run's own journal; keep this one as evidence. |
| `...: the registry anchors the end-of-run journal's final record hash; this file is a durable log` | With `-final-hash`: a durable log's chain is its own and no registry anchors it, so it is the wrong kind of file for this check, not necessarily an incomplete one. Exits 1, prints no table. | Leave `-final-hash` off for a durable log, or give the run's end-of-run journal. |
| `-final-hash belongs to reconcile` | Refuses before reading any file: no other report checks an anchor. | Give `-final-hash` only with `reconcile`. |
| `-final-hash names one run's final record hash, so name exactly one journal with it` | Refuses before reading any file: one anchor belongs to one run. | Name exactly one journal. |
| `...: no anchor given: an absent registry entry is not agreement with a final record hash` | Exits 1: an empty `-final-hash` is not a pass. | Give the value of `artefacts.final_record_hash` from the run's registry entry, or leave the flag off. |
| `...: the engine's refusal mark cannot be paired with its report, so whether the engine counted the report is not known: ...` | Every report but `fills` refuses the file; `fills` lists it with every unmarked fill `not recorded`, or refuses it too when it also holds a version 2 processing failure ("Example questions", above). | Leave the log unchanged. Read `fills` and the log's own lines, check every open order and execution at IBKR, and open an issue with the record named. |
| `N fills not yet covered by a snapshot` | Prints the table of what was compared, then exits with status 1 (with a journal that compared nothing and no disagreement or refused fill, it prints no table and counts only the journals that did compare): those fills came after the account's last snapshot, so nothing has checked them. | Run it again after the next snapshot, or give `-allow-trailing-fills` when you accept that those fills are unchecked. |
| `N fill(s) the engine refused are not reconciled: IBKR may still have made them ...` (also after a disagreement) | Prints the table of what was compared, then exits with status 1, with or without `-allow-trailing-fills`: the engine's book leaves a refused fill out, but IBKR may still have made the trade, and the log cannot tell. | Find each refused fill with `fills` (engine `refused`), read its execution ID at the line shown in the `journal` column, and check it against IBKR's own trade records; if IBKR made it, follow the engine's runbook for a refused report ([engine](engine.md#a-venue-report-the-engine-refuses)). |
| The `reconcile` table with rows marked `DISAGREES`, then `N disagreement(s) between the fills and the account snapshots` | Prints the whole table, then exits with the error. It does not decide which side is right. | Investigate before trusting either the fills or the snapshot: compare with IBKR (`docs/runbooks/reconciliation.md`). |

### Refused reports

A refusal can name another account anywhere, even inside an envelope ID
or an escaped reason. If a journal or the committed part of a durable log
contains **any** `strategy.input.refused` mark, including a damaged or
misplaced one, every view and error withholds recorded identifiers, text and
values from **that entire file** (ADR 0028). This includes records before
the mark and records outside the filter. Filters still use the original
values. The rule is the same for text, CSV and JSON.

Use the `journal` column to locate the original record privately. For example,
`run.log:line 8` means the eighth line, counting the header and commit lines.
The `seq` column counts records only. Other cells show `(withheld)` or fixed
labels such as the fill outcome, `report-refused` or the reconciliation
verdict. Even an accepted fill in that file has its IDs, quantities and
prices withheld. Files without marks keep their normal rows. Because
`totals` combines files, it checks the sums but shows one `(withheld)` row
if **any** supplied file has a mark.

When reporting a damaged mark or processing failure, the tool gives the
mark's line and, for a grouped decision, the preceding input's line.
A mark before the first input has no preceding input. The error
`unsupported refusal mark schema version` gives the mark's line and, for a
mark grouped as a decision, `after input line N`; a mark before the first
input, or recorded as an input, gives only its own line.
A paired version 2 failure says
`state needs investigation`. Errors never quote the recorded reason or
validation text from a marked file. Reconciliation still reports counts of
disagreements, refused fills and unchecked fills. Keep the original file
private and unchanged.

A damaged line cannot stall a report, in a marked file or any other: a file
holding a line longer than 8 MiB, its header line included, is refused (only an
unfinished line after a durable log's header may be left out instead, as a torn
tail is), and a line with very many keys is refused or read in time proportional
to its size.

## What it reads, and what it does not

Every report reads `strategy.input.refused` version 1 beside its input.
Version 2 means the engine counted a report and then failed. Every query
refuses that file, unless a mark in it cannot be paired, which is reported
instead (above) ([engine](engine.md#a-report-counted-before-the-engine-failed)).

It reads fills of versions 4 (Turtle), 5 (whole-share target-weight) and
6 (fractional target-weight); order lifecycle changes of versions 1 (Turtle
stop orders), 2 (whole-share venue reports), 3 (whole-share synthetic reports),
4 (fractional venue reports) and 5 (fractional synthetic reports). A synthetic
report at a venue version, or a venue report at a synthetic version, is refused.
It also reads planned orders of versions 1, 2 and 3 (2 is a sale back to 98%,
3 uses fractional units), risk-gate releases of versions 1 through 4 and
refusals of versions 1 through 5 (version 3 adds the broker figures, refusal 4
adds the pending-cash-decrease reason, and release 4 and refusal 5 use fractional units),
withheld sales back to 98% (`risk.sale.withheld`, listed by `refusals` with
their reason, `lapsed` included), skipped trades of versions 1 and 2
(`strategy.order.skipped`, whole-share and fractional, listed by `orders`),
retired orders of versions 1 and 2 (`execution.order.retired`, whole-share and
fractional, listed by `orders`; one it cannot read is an error, as for every
type here),
engine-state changes of versions 1 to 3 (version 1, which the retired Turtle
engine wrote, knows only a halt of the whole engine for a missing protective
stop; a version-1 record that says degraded, names a scope or gives any other
reason is refused, as the engine refuses it; only version 3 states the
instrument of each order a degraded scope names, or that the incident's orders
are unknown, and an earlier version stating either is refused),
kill switches, rebalance clearances, approvals, symbol changes, split
corporate actions (`market.corporate-action` versions 1 to 3, read through the
engine's own upcaster; delistings, dividends and symbol-change actions are
passed over), cash-in-lieu decisions (version 1), Delisting Exits
(`strategy.campaign.exited` version 2 with reason `delisting`; exits for
any other reason are passed over), and account
snapshots of versions 3 (whole-share positions), 4 (whole-share positions and
cash), 5 (fractional positions), 6 (fractional positions and cash) and 7
(as 6, when IBKR gave no settled cash); cash is not reported. The equity-and-cash snapshot (version 2), which holds no
positions, is passed over by design, but aggregations refuse a nonzero
`quantity_scale` on that schema. `totals`, `positions` and `reconcile` refuse
any record stating a `quantity_scale` other than 0 or 10000
(`unsupported quantity scale`), or stating `quantity_scale` more than once in
any letter case, even one of a type they pass over.

Every payload it reads (each type above) is refused if any object in it, at
any depth and inside lists too (a snapshot's position, say), states a key
twice in any letter case (`key "..." is stated more than once`), since the
decoder would keep whichever copy came last. So is a record whose line or
envelope states a key twice (two `payload` objects, say), in either format,
and a file whose header line states a key twice at any depth is refused
whole (`refused, the header states a key twice`). Every error about a record
masks any IBKR account number in it to its last two characters
(`<account …67>`): `unsupported quantity scale`, `mixed quantity scales`,
`cannot upcast whole-share quantity`, the two split errors in `positions`
and `reconcile`, and an invalid payload's own validation text (an approval's,
say). The number is masked even when the recorded id begins with a tab, a
control character or an invisible one that the error prints as an escape
(`"\t<account …67>"`), and when text the error prints as recorded, a record's
type or an instrument id, puts a backslash before it (`\<account …67>`). In
a file with a refusal mark these errors give only the line and a fixed
explanation, as every payload error there does: `line N: invalid record payload (withheld)` for a field stated twice,
`line N: ambiguous record (withheld)` for a line or envelope stating a key
twice, `line N: invalid quantity metadata (withheld)` for a repeated scale,
and the error's own summary (`line N: unsupported quantity scale
(withheld)`, say) for the others.

It does not report the broker snapshots, the margin readings and alarms, the marks, the bars, deposits,
withdrawals and costs, withheld decisions, the morning reconciliation's results (`risk.reconciliation.result`;
the engine-state change one causes does show in `refusals`) or alert
acknowledgements. For those, read the alert, the dashboard, or the file
itself.

## What backs it

- ADR 0017 (journal tamper-evidence) defines the journal and its hash chain,
  which the tool verifies with the same code the engine uses (`journal.Verify`).
- ADR 0027 (durable log) defines the live log form, read as described above.
- Tests: `cmd/journal-query/main_test.go` drives the command line against
  small hand-built journals whose totals are added up by hand, including
  tamper refusal, byte-identical files after every report and format,
  date and account filters, CSV and JSON, and a deliberate position
  disagreement. `internal/journalquery/journalquery_test.go` covers the query
  logic itself, among them `TestSkippedTradesAreListedWithTheOrders`.
  `internal/journalquery/retired_test.go` covers retired orders:
  `TestARetiredOrderIsListedAfterItsRelease`, and
  `TestAnUnreadableRetirementIsRefusedByRecord`.
  `internal/journalquery/splits_test.go` covers splits and cash in lieu:
  `TestASplitsCashInLieuThenAFullExitLeavesNothing` (100 shares, 1 lost,
  99 exited: position 0, the empty snapshot agrees), the target-weight
  ratio, and each refusal by record.
  `internal/journalquery/delisting_test.go` covers delistings:
  `TestADelistingClosesATurtleHoldingWithNoFill` (an entry of 100, then a
  delisting: position 0, the empty snapshot agrees), a redelivery applied
  once, a holding left after a partial stop, the snapshot and trailing
  rules, and each refusal by record.
- The tool opens each file read-only and closes it before opening the next.
  It streams durable logs and reads end-of-run journals in full. If the first
  line exceeds the 64 KiB used to identify the format, it reads the whole
  file to identify and verify it.
