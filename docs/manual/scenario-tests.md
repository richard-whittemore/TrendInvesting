# Scenario tests: whole trading days on one clock

*For the owner. What the whole-day scenario tests check, why they exist,
what they leave out, and how to add one.*

## Why they exist

On the first paper morning, 2026-11-23, every unit test passed, and yet the
adapter retired Boost's first order as "session over" instead of sending
it. The unit tests checked each part on its own. Their fixtures fixed
"today" at the close's date while their clock read the next morning, so the
parts agreed with each other and were wrong about the real day. Nothing
checked a whole trading day with every part reading the same time.

The scenario tests do that. Each one plays out a paper day, or a few, the
way [paper trading](paper-trading.md), "A paper day", describes it, with
the real programs, and checks what must happen.

## One clock for everything

A scenario has **one clock**, and every part reads it:

| Part | What it takes from the clock |
| --- | --- |
| The data job (`ti-data`, run as the server's timer runs it) | The time it runs: which session is settled, which file it writes |
| The adapter's start command (`python3 -m adapter.ibkr run`, with the same options as the server's unit) | Its time, and its "today", which is the New York date of that time and nothing else |
| The stand-in for IB Gateway | IBKR's server time and the connection time it gives each time the adapter connects |
| The real engine (`cmd/engine`, built once for the whole run of tests) | Its start (`-as-of`, the run's declared start), and the time on every input it is sent |
| The Flex reader's executions proof | When the statement was asked for (5:30 that morning) |

No part has a "today" of its own. A scenario moves the clock from one
moment of the table to the next (5:30, 6:05, 10:00 the next day, ...) and
starts the adapter at each, as the server would. The scenario's one clock
only moves forwards, and the harness refuses any attempt to move it back.

**What is real and what is not.** The engine, the adapter's code and the
data job are the real ones. Only IBKR and Massive are stood in for:
IB Gateway by the same stand-in the adapter's other tests and the paper
rehearsal use (it answers in the shapes IBKR's own `ibapi` delivers), the
Flex reader's executions proof by its file written exactly as the reader
writes it, and Massive by invented prices. Every account number and price is
invented, and so is every contract number but SPY's, which is IBKR's own. The tests start one engine per scenario at a
time and stop only that engine. Scenarios 5a, 5b and 9 (twice) also kill it (SIGKILL,
that one process) and start a second engine resumed from its log, as after a
crash.

## The scenarios

Each test's description is a small "A paper day" table for its scenario:
when, what happens, and what is checked. In plain words:

| # | The day | What must happen | The manual's rule |
| --- | --- | --- | --- |
| 1 | A weekday morning: Monday's close delivered Tuesday at 6:05 | The engine decides Monday from a reading as of Monday's close; its order reaches IBKR on Tuesday morning, once, as a whole-share DAY limit order exactly as released, and IBKR's acceptance reaches the engine | [paper trading](paper-trading.md), "A paper day" |
| 2 | Monday after a weekend: Friday's close delivered Monday | The order reaches IBKR on Monday, the next session after Friday | the same |
| 3 | A Monday market holiday: Friday's close delivered on the holiday | The order goes to IBKR on the holiday; on Tuesday IBKR fills it and the fill reaches the engine once, with nothing sent again | the same |
| 3 | The adapter down on that holiday: Friday's close first delivered Tuesday at 6:05 | One reading, taken Tuesday, as of Friday's close; the engine decides Friday and its order reaches IBKR once, on Tuesday, and is not retired | the same |
| 3 | Friday's close first sent to the engine on the Wednesday after the holiday (Tuesday's reading of Friday was recorded, then the adapter died before the close went) | The order's day is Friday's, long over, so the adapter retires it (`session over`) and nothing is sent | the same |
| 4 | The adapter down from Friday to Wednesday while the data job runs each morning | On Wednesday one reading, as of Tuesday's close, goes behind all three files; Friday and Monday are withheld (`stale-account-snapshot`, the reading is after their closes), so nothing is ever ordered for Friday; Tuesday is decided and its order goes out Wednesday | the same; [reconciliation](reconciliation.md) |
| 4 | Friday's close first sent to the engine on Wednesday (Monday's reading of Friday was recorded, then the adapter died before Friday's close went) | The engine decides Friday and releases an order; its day is Friday's, long over, so the adapter retires it (`session over`, by the adapter) and nothing is sent | [paper trading](paper-trading.md), "The link stayed down past the end of the order's day" |
| 5 | The adapter dies just after reading the engine's reply to Monday's close, before acting on it, and starts again Wednesday morning | It asks the engine for the waiting reply again; the order's day is Tuesday, when the input was recorded, so it is retired `session over` and never sent | the same |
| 5a | The engine commits Monday's close and the reply is lost on the socket before the adapter reads it; the engine crashes and is resumed from its log, and the adapter starts again Tuesday morning | It asks again and the resumed engine hands over the same reply; the order is sent once, on Tuesday, and a further start sends nothing more | [re-delivery](redelivery.md), "What it does" |
| 5c | The same lost reply, with the engine still running and only the adapter started again Tuesday morning | The same engine process hands over its recorded reply; the order is sent once, on Tuesday, and a further start sends nothing more | [re-delivery](redelivery.md), "What it does" |
| 5b | The same lost reply and engine resume, with the adapter not started again until Wednesday morning | The order's day is still Tuesday, when the input was recorded, so it is retired `session over` and never sent | [paper trading](paper-trading.md), "A paper day" |
| 6 | IB Gateway's socket closes just before an order is placed | The adapter stops and sends nothing, and stops again if started with nothing decided. A `relay.py resolve ... --resend` on the order's day lets it go out once; the same command the next day is refused, and nothing is sent | [paper trading](paper-trading.md), "IB Gateway closed the connection as an order went out" |
| 7 | A fill at 10:00, then the next morning's close | The Flex reader's proof lists the 10:00 fill; the reading stands for the close with no cash drift and nothing unexplained; the engine's reconciliation is matched or explained by the fill, the account stays Normal, and the engine decides the day | [paper trading](paper-trading.md), "A paper day"; [reconciliation](reconciliation.md) |
| 8 | The Traditional IRA's month-end rebalance, its Friday close delivered Monday | The momentum engine decides the month; every order is a whole number of shares (the one-share increment, ADR 0026, 2026-11-29) and reaches IBKR on Monday as a DAY limit order | [momentum](momentum.md), the D7-F section; [paper trading](paper-trading.md), "A paper day" |
| 9 | The IRA starts holding a stock the month does not pick; its whole-share sell partly fills, the adapter dies holding the execution before its commission report arrives, the engine crashes and is resumed, IBKR delivers the same execution again with its commission, the engine crashes again with the fill in its log and is resumed, and IBKR delivers the execution again at the next start, when the rest of the sell is cancelled | Exactly one fill and one fee reach the engine, and the resumed engine's log holds that one; no reply to any input releases a buy until the cancellation ends the sell; the buys then go out in whole shares, their cash exactly the starting cash plus that one sale's proceeds less its one fee and the 1% cash buffer | [momentum](momentum.md), "Sells first" and "The buy budget"; [restart](restart.md) |

Scenario 4 is in two parts because the chain behaves differently from what
was first expected. With the adapter simply down, Friday's close is never
ordered at all: the engine refuses to decide a session from a reading taken
after it. An order is retired `session over` only when Friday's reading was
taken in time and its close reached the engine late.

**Shown to fail without the fix.** Against the adapter as it was before
the fix of 2026-11-23 (dating an order by its close instead of by the day
its input was recorded), scenarios 1 and 2 fail: the order is retired
"session over" instead of sent. So do 3, the first part of 4, 6, 7, 8 and
9, whose orders are also sent the morning after their close.
Against the adapter as it was before 2026-12-15 (counting weekdays, not
NYSE sessions), the second row of 3 fails: the order is retired "session
over" on Tuesday instead of sent.

## What they leave out

- **Boost's real averages.** The Boost scenarios run the shipped Boost
  configuration with its 200-day average cut to 5 sessions, so a warm-up is
  six sessions long. They check the day's chain, not the
  rule's numbers; [parity](parity.md) checks those.
- **The Flex reader itself.** Its executions proof is written as the
  reader writes it; the reader's own tests cover reading IBKR's statements.
- **Costs.** Scenario 7 has no interest, fee or commission adjustment, so
  the Flex reader's costs ledger plays no part (ADR 0019, amended
  2026-12-04; [reconciliation](reconciliation.md)).
- **The IRA's data job.** Scenarios 8 and 9's daily files are written as
  the data job writes an IRA's compact stream, from a small invented
  universe (scenario 9 adds its held stock's bars itself); Massive's
  universe and the ranker are not run.
- **Operator instructions.** No scenario passes the engine an operator
  inbox. The engine checks an instruction's time against the real clock, so
  a kill-switch or clearance scenario on an invented date needs that check
  given the scenario's clock first.
- **Real IBKR.** Nothing reaches IBKR or Massive. The paper rehearsal
  (`deploy/rehearse-paper.sh`) tries the whole run with the real engine and
  adapter, but against the same fake gateway the scenarios use
  (`adapter/ibkr/tests/fake_tws.py`), so it proves nothing about the real
  Gateway. The real Gateway is first tried on the server: the dry-run days
  ([runbook](../runbooks/first-dry-run-day.md)) read the account and
  reconcile against it, and the hand-run first paper order
  ([runbook](../runbooks/first-paper-order.md)) is the first to send it an
  order.

## What can go wrong, and what the program does then

The scenarios are tests: nothing runs them on the server and nothing pages
you. You see a failure in a pull request's checks, which run them on both
kinds of processor, or in `make check` or `make scenario-test` and its exit
status.

| What you see | What the program does | What you do |
| --- | --- | --- |
| A scenario fails, naming the day and what did not happen (an order retired instead of sent, sent on the wrong day, a reading not as of the close, a reconciliation not matched) | The check fails and nothing is merged; the failure quotes the last lines the adapter logged | Treat it as a change to what a paper day does: read the scenario's table, find the change that broke it, and fix the code, or, if the rule itself changed by your decision, change the scenario and its row above in the same change |
| A scenario's adapter "stops by itself" with exit 1 where the table expects it to run | The test fails with the adapter's stop message | The stop message is the one the adapter would give on the server; look it up in [IBKR adapter](ibkr-adapter.md) or [paper trading](paper-trading.md), "What can go wrong" |
| The engine does not build or does not start listening | Every scenario fails at its start ("the engine stopped at its start", "did not listen") | Run `make engine` to see the build error; the scenarios need Go, as the rest of `make check` does |

## Running them

They are part of `make adapter-test` and of `make check`. On their own,
from a checkout:

```sh
make scenario-test
```

They take well under a minute once the engine is built (they build it
themselves, once; `TI_REHEARSAL_ENGINE` names one already built).

## Adding a scenario

1. Write the day as a table first, in the style of "A paper day": when
   (New York time), what happens, what must be checked. Name the rule it
   checks, in the manual or an ADR.
2. Add a test to `adapter/ibkr/tests/test_scenarios.py` whose description
   is that table. Use `begin(first_decided)` for the account's first run,
   `morning(day, until)` for a 5:30 proof, a 6:05 file and the adapter, and
   the scenario's `at(day, hour, minute)` to move the one clock. Change
   IBKR only through the stand-in (`s.gateway`), the account through
   `s.cash`, `s.held` (and, for an IRA holding a stock, `s.settled`) and
   `s.book()`.
3. Never give any part its own date or time: every time comes from the
   scenario's clock (`adapter/ibkr/tests/scenario_harness.py`).
4. Run it and watch it fail first where the code is wrong; then make it
   pass. Use invented prices and accounts only, and invented contract
   numbers for everything but SPY.
5. Add its row to the table above.

## The tests

- `adapter/ibkr/tests/test_scenarios.py`: the scenarios above.
- `adapter/ibkr/tests/scenario_harness.py`: the one clock, the stand-in
  Gateway on it, and the real engine, data job and adapter started on it.
