# Trend Investing

A stock-first research and trading platform for one owner's IBKR
accounts. It tested strategies against history, and it runs the two that
survived the research as automated engines on one small server, where
every decision is written down before anything is sent. Today both run
there on IBKR paper trading: Boost for the joint account and Momentum for the
Traditional IRA. It is not a claim that any strategy will be profitable.

## What it trades

| Account | Rule | Where it stands |
| --- | --- | --- |
| Joint taxable account, on margin | [**Boost**](docs/manual/boost.md) targets 98% in SPY. After a sharp drop in an uptrend, it raises the target to 147% until SPY closes strictly above its 5-day average | On IBKR paper trading since 2026-11-20, after a dry run on the server from late October. Its first paper order filled at the open on 2026-11-24. No live order goes out before the limited-live gate |
| Traditional IRA | [**Momentum**](docs/manual/momentum.md) ranks qualifying US stocks each month by their adjusted return from 252 sessions ago to 21 sessions ago. It picks up to 25, highest return first, with at most three per labelled sector. The bond sleeve grows with the owner's age. Buys spend the month's sale proceeds at once, settled or not (plan decision D5), and keep 1% of the account in cash so it never borrows. The owner chose fractional shares (plan decision D7-F), but IBKR refuses fractional orders sent through its API, so for now every order is in whole shares (ADR 0026) | On IBKR paper trading since 2026-11-30, after a dry run and the IRA's own paper gate, under its own Gateway (`ti-gateway@trad-ira`) and its own adapter (`ti-adapter@trad-ira`). Its first month-end rebalance was sent and filled on 2026-12-01. The real IRA is a cash account, where buying with unsettled sale proceeds and selling before they settle can be a free-riding violation (IBKR's documentation, cited in ADR 0026, amendment of 2026-12-25). For it, a `cash-account` budget source (no buys in a selling month; recent sale proceeds excluded) is built from Momentum rules 1.52.0 but not switched on: the paper IRA stays on `total-cash`, live with `cash-account` is refused until sales the run cannot see are covered, and the adapter refuses every buy under it until its cash limit is mapped. Before it goes live, it needs either the remaining slices (sales the run cannot see, the recorded settlement calendar, the adapter's cash limit) and its configuration switched, or the account switched to IRA Margin, the owner's pending step under [plan decision D5](docs/live-trading/plan.md), with IBKR's confirmation that the account type lets a buy use unsettled sale proceeds (plan section 5, "IRA execution"). The Roth IRA is on hold (owner decision of 2026-11-03). Provisioning supplies its dry-run template and enables its data and reporter timers. Its engine and adapter stay stopped |

The Traditional IRA runs D7-F at a one-share increment. D7-L is retired
and kept for replay (ADR 0026). Buy scaling with the cash buffer has its
own tests. Its [backtest comparison](docs/manual/parity.md) is still pending:
the owner runs it by hand from
[a runbook](docs/research/parity-892-runbook.md). A PASS from its comparison is provisional: it is cmd/parity's PASS plus format checks, and the checks table is not yet read row by row nor fill quantities reconciled with each order's quantity and final status (the runbook, Step 5).

The research that found them is kept. The edge search that produced Boost
and Momentum stays live in `research/edge-search`. The earlier lines, a
source-verified **Turtle** control adapted to stocks, a rules-based
**Sublime** control and futures tests, found no edge and are kept as history
in `research/history` (its README gives each one's result). Turtle and the
LEAN backtest path built for it are retired (ADR 0029). The git tag
`turtle-final` keeps all of Turtle's code and evidence.
`docs/running-a-backtest.md` lists the fixes missing from that tag.
The LEAN adapter, the backtest command, its run registry, its fill simulator
and the Turtle reducer have left the live tree. So have its
Notional Account, campaign dividend, watchlist, exit order, order proposal,
Campaign progress (opened, Unit added, Units stopped, evaluated), Protective
Stop, instrument classification, universe eligibility, Setup and Signal event
payloads, which nothing live read. The rest of Turtle's event payloads, the
sizing arithmetic they are checked with and its recorded rules versions are
still here (ADR 0029, “Consequences”).

The owner's manual, `docs/manual/README.md`, says in plain language what
each piece does, which decision backs it, and what can go wrong. Its table
"Built today and not built yet" is the one list of what is finished.
Each row has its own file under [`docs/manual/built/`](docs/manual/built/).

## How it is built

- **Go** owns strategy rules, portfolio risk, state transitions, deterministic
  replay and the durable log (`internal/`, pure; `cmd/` is composition only).
  `transport/` connects the adapter to the engine over a Unix socket.
- The **IBKR adapter** (`adapter/ibkr/`, Python) owns live market data and
  brokerage through IB Gateway (ADR 0025).
- The Python [data job](docs/manual/market-data.md#recording)
  (`adapter/marketdata/`) checks every page of Massive's bars, ticker listings,
  splits and dividends before recording them. A malformed page or a request
  for more than 300 pages or 256 MiB of pages leaves the session or action
  window open for retry. Before installing a recording, the job checks the
  serialized file against the 256 MiB and 64-level nesting limits. Grouped
  bar replay, backfill and the pre-upgrade check use the same
  [streaming checks](docs/manual/market-data.md#recording) and never retry
  by reading the whole file.
  Request diagnostics identify the endpoint without printing URLs or query
  strings. If a directory sync fails after installation, the complete file
  is already in place. Check that it reads before retrying.
  The job checks individual splits and dividends when it reads the recorded
  windows for the requested tickers. For whole-market bars it checks the raw
  adjustment flag and each bar's New York date at fetch and replay.
  Before publishing a [Momentum stream](docs/manual/market-data.md#a-job-for-the-iras),
  the job checks sector recordings across the full seven-day look-back.
  It refuses a new stream if the encoder sees different sector files or
  a different set of sessions without a universe.
  If a downloaded sector source maps none of its unambiguous labels, the
  firing stops and saves the first refusal in `sector-refusal_<session>.json`.
  A standing refusal holds publication for both IRAs, even for an older
  session run by hand. A verified pair with at least one mapped label
  or a matching owner decision clears the hold. Replay still has to match
  byte for byte. Stop and disable every data timer and show the owner
  the error if this firing's download is refused, evidence cannot be
  checked or a refusal disappears between checks.
  See [IRA recovery](docs/manual/market-data.md#a-job-for-the-iras) for
  the download window, the pending owner command and how to restore
  the timers' previous settings after clearance and replay checks.
  The job applies the same Nasdaq row checks at download, verification and replay.
  Verification and replay also reject duplicate IWV fields, URLs outside
  the two HTTPS sources and fetch times outside the writer's UTC format.
  A failed recording lookup or incomplete directory read stops publication.
  One-day recovery is built and awaits a `ti-data` install. After quarantine,
  with both jobs idle and no retraction in progress,
  [`ti-data --data DATA --refetch DATE`](docs/manual/market-data.md#re-fetching-one-grouped-file)
  can restore a past session's grouped bars. It reads every
  `retraction_*.json` by the session recorded inside, and a
  `retraction_DATE.json` present under the day's own name refuses too. It
  refuses a retracted day, a day any run has published or passed, a missing `DATA/streams` or a
  later grouped or universe recording. It leaves universe recordings and
  published streams untouched.
- Boost and Momentum each have a package under `internal/targetweight/`
  behind one strategy interface (ADR 0029). The engine refuses any strategy
  outside its one list, `liveStrategies` in `cmd/engine/compose.go`.
  Adding one takes a package, a list entry and a configuration section
  (`docs/development.md`, "Adding a strategy").
- Every consequential input and output is an ordered, versioned event. Each
  engine streams its inputs to a hash-chained durable log before answering,
  and a crash resumes from that log. A run stopped cleanly is never
  resumed, only followed by a fresh run the owner approves (ADR 0027).
  Projections are rebuilt
  from it; there is no database.
- In [account state tests](docs/manual/engine.md#account-state-in-tests),
  a writer records whether Boost or Momentum accepted the owner's approval.
  If the strategy refuses it, the log keeps the approval and records the
  start as unusable. The engine stops before listening for the adapter.
  The start is also unusable if the writer cannot build or record the
  first account state after configuration, if processing input 2 fails,
  or if a refusal at input 2 stops the run. In all these cases the
  writer refuses every later input before the strategy sees it.
  The Boost opening builder reads the handler and risk gate after a
  successful dry bar or an approval. The opening latch must match the
  accepted approval. It must be off for a dry bar or a refused approval.
  An accepted starting book supplies both cash comparisons, even on a
  fresh run with a previous log. The gate still has no snapshot.
  Both Boost and Momentum stop before commit if the decoder would have
  to rewrite a starting instrument ID or the ID already contains
  the replacement character (`U+FFFD`).
  The dry bar or accepted approval must match the run's configuration
  hash and full strategy version, including the build. The Boost builder
  refuses repeated or non-ASCII keys at any depth in the dry bar or a
  refused approval. An accepted approval must come from the engine and
  match the one the handler accepted down to its bytes, ID, schema
  version, source, strategy version, configuration, input number and times.
  The writer gives the handler its own copy of the bytes, and the
  builder requires that its own handler, and only it, accepted the
  approval during the writer's call for that input.
  The builder stops before commit for a refused first dry bar, a recovered
  decision or an incident still in force. It also stops if an accepted
  approval lacks a new book with readable cash in `USD`, or if the
  handler already tracks a watched, undecided or rejected order. Even
  a margin reading that left the alarm clear rules out a fresh gate.
  After a usable start, Boost tests link each later state to the last
  one in that run. After an accepted starting book, an accepted version 4
  account snapshot states the daily and gate books from its own input,
  including when it restates a sell reservation. The writer checks the
  gate's book and stops before commit on evidence
  it cannot state exactly (a foreign source, rewritten text, missing
  positions, a cutoff or cash member under another key spelling, a
  fractional-second cutoff or a cash figure that does not read back).
  The test writer limits both inputs' `total_cash` and the snapshot's
  `net_liquidation` and `settled_cash` to 64 bytes and the adapter's
  decimal exponent range, even for zero. Each non-null figure must
  read back exactly as a zero or normal 64-bit float. A refused snapshot
  must also be valid JSON with at most 512 nested objects and arrays
  so the adapter can read the log on restart. Every other number in it
  must fit the same bounds and read back exactly through the adapter's
  `exact_loads`, which accepts exact subnormals.
  It checks the reconciliation's original cash figure, the pair's
  currency and the result against the gate. A cash comparison
  stops before commit because the writer cannot yet update cumulative
  or pending cash. In direct tests a matched holdings comparison without
  cash can complete just the daily pair. The writer stops if the latest
  snapshot is refused and an older daily pair is complete or completes
  later, even if the refused snapshot's reconciliation arrived. A refused
  snapshot after a stated sell stops before the book checks with
  "cannot change a stated Boost sell reservation (ADR 0030 §2)".
  A refusal that commits leaves the previous books in force. No applied
  reconciliation commits an account state yet. A handler refusal still
  stops the run with its input and refusal mark. On every later input
  the gate's account observation must match the stated snapshot's cutoff
  and holdings (none before one), and the writer re-checks each mark's
  outcome, error and text against the last stated mark; the handler's
  mark must equal the stated one. Anything else stops before commit.
  The Boost test writer records an ordinary paper buy or sell at the
  deciding close, including the shares reserved for a sell. A dry buy
  ends by synthetic cancellation in the same group. The next stated input,
  even a bar, mark, Flex transfer or ordinary refusal, moves delivery from
  `committed` to `released` once. Neither stage proves IBKR saw the order.
  A switch set to off replaces standing and keeps any approval ID.
  For a paper buy, the first applied status records the acknowledgement
  and venue ID. A submission still awaits a verdict. Later reports keep
  the first acknowledgement and first venue end. A refused paper status
  records which earlier orders it might name. A refused retirement or
  clearance names none. Each refusal keeps its checked mark.
  An accepted owner clearance ends the order as `cleared` and leaves any
  sell reservation in force. With the Boost holding unchanged and no
  venue naming, listing or venue end, a later accepted snapshot restates
  `working_sells` with the new snapshot ID and the sum of the release
  quantities, including cleared sells. The release writer refuses a new
  release while an earlier sell still reserves shares. The
  [order checks](docs/manual/engine.md#account-state-in-tests) explain
  which guard stops each unsupported history and the message it gives.
  Every counted close, including warm-up, requires an exact `period_end`
  key and a whole-second cutoff. Before stating a decision, the writer
  checks earlier orders for owner clearance, venue acknowledgement,
  acceptance, possible naming, a venue ID or an end without proof of
  synthetic cancellation. Any of these stops construction, even if the
  target omits that history.
  A deciding close with no snapshot as of that close states its one
  withheld target and moves only the latch when no paper order is stated
  and no missing-bar session is pending. The writer checks each deciding
  close against the prior latch and target in force. Applied sell
  statuses, rejection history, other deciding closes without a release,
  a stale close behind a paper order, a pending gap, dry sells and live
  releases still stop construction.
  A second bar before the close keeps its error without a refusal mark.
  If a close advances the session and then fails, or the builder cannot
  state the result, the recorder stops without committing that input or
  delivering any decisions, even a release triggered by a broker snapshot.
  Interleaved runs keep separate logs even when both starts use
  `account-state:2`.
  The Momentum opening builder records the risk gate's standing and the
  configured cash rule. A dry calendar or refused start leaves the books
  empty. For an accepted approval, the builder checks the input ID, schema
  version and SHA-256 hash of the payload bytes against the handler's
  in-memory record. The writer must also show that this handler alone
  accepted it in this call. Missing or mismatched evidence stops the
  recorder before commit. On a match, the owner's book starts the
  cumulative and daily comparisons at approval time. The gate book
  stays empty.
  Like Boost's, a dry calendar or accepted approval must match the run's
  build, and only an accepted approval must come from the engine. The
  gate must hold no switch, reading, alarm or incident, and the handler
  no account snapshot. A carried rebalance, a restored incident or a
  comparison that needs an earlier log stops the recorder before commit.
  The approval alone cannot identify the earlier group.
  After a dry calendar or accepted paper approval, Momentum tests link
  later states across price marks, switches, transfers and refused order
  reports. A paper run must stay armed and approved with the same
  approval ID, schema version and payload hash. Calendar, bar and
  session history require the dry opening.
  A second bar for the same instrument and session must have the same
  adjusted base or the builder stops. For a second bar or stale mark, the builder must
  verify the previous observation and the error text. The refusal keeps
  its original error and gets a state without a refusal mark. The next
  input links to that state. With no order history, a refused order
  status or dry-run retirement keeps its version 1 mark before a state
  whose report names only that mark. The builder checks the mark's
  source, times, configuration hash, full strategy version and reason.
  On paper the writer must prove which handler refused which report.
  Retirements lack that evidence and stop the build before commit.
  A switch set to
  off or a Flex transfer is stated only if the handler's gate equals a
  fresh one with the stated switches and transfers replayed. A switch set
  to off replaces standing with its input ID and keeps the paper
  approval ID, including after resume. A stale or foreign switch
  keeps the gate's own error with no replacement. A later reconciliation
  at Momentum's quantity scale is explained by the transfer, fresh or
  resumed. A transfer without the Flex ledger's identity (source, ID,
  times, no provenance links, text decoded as written and an unpadded
  transaction ID, so no transaction is stated under a second ID), or not
  written as the exact decimal read, stops the builder, as does a switch
  that is not the operator tool's own record, byte for byte.
  An engaging switch and other later inputs stop the builder before
  commit.
  In the engine tests, dry and approved paper Momentum runs take the switch
  and transfer from disk before a mark. After a crash, the delivery
  marker keeps the switch from being delivered again. Each run applies
  and states each input once.
  Only tests enable this writer. They select `NewAccountStateRecorder`
  to check account states and refusal marks before each commit.
  Before creating a log, the engine refuses a missing handler or a
  recorder choice that disagrees with the handler's `WritesAccountState`
  declaration.
  In dry Boost and paper Momentum tests, turning on the writer keeps
  the first reply byte for byte the same. The log and journal keep
  account state. The adapter still sees the original decision numbers,
  including on orders and changes to engine state. After a simulated
  Boost crash, repeating the request reproduces the original adapter
  reply byte for byte. The durable log still numbers every decision,
  including account states.
  If the engine cannot number or encode the committed decisions for a first or
  repeated reply, it refuses every later input before applying it.
  While the engine is still serving, the tests ask again immediately and
  after newer inputs. A matching request gets its saved decisions or
  refusal without another log entry. After a dry Boost restart, the
  same close returns the same filtered reply even when operator and
  Flex inputs shifted its number. A conflicting request is refused.
  Neither writes another group. In paper tests for both strategies,
  a repeated partial fill under a new input ID leaves the same books
  as a single delivery, including Momentum's buy budget.
  A request that passes the source, type and run-identity checks and
  reuses a committed ID with different content or at a disallowed
  sequence gets only a conflict. Both repeats and conflicts leave pending
  operator and Flex inputs untouched.
  The crash tests resume a copy taken after a group was flushed. With
  the writer off and on, the new log matches the copy byte for byte.
  The engine sends nothing until asked, even with a clearance and
  transfer already waiting when it resumes. A matching repeat at the original
  number returns the same reply or refusal without recording another
  release or crediting a fill twice.
  After an accepted approval, the tests check that a clean stop installs
  the journal, reports the run and marks the log in that order. Neither
  the stopped run nor an older copy of its records can be resumed.
  In synthetic crash logs for dry Boost and approved paper Momentum,
  changing only `orders_unknown` in the first state stops replay at
  input 2 even with a valid hash chain. The new log keeps only the
  configuration. Unchanged copies resume byte for byte.
  Once the test engine is listening, a rejected group gets no decisions
  and one error reply if it fits and the decision finishes in time.
  The engine stops before applying the next request. The log ends at
  the previous commit, with no clean stop marker. When the journal
  fits, it keeps the input and every decision up to the first one that
  fails its envelope check. A decision rejected for its content is kept.
  Strategy tests send ambiguous payloads (a repeated key or a key outside
  ASCII) for all six marked input types. Each is refused before counting
  with one mark and no new account state. Its bytes stay intact and both
  readers refuse the line. Engine tests repeat every case through the
  engine's own composition, with the writer off and on, and check that both
  `-resume` and a fresh `-approval` refuse the log for a person. When the
  flush succeeds within the deadline and the reply fits, a refused fill
  or snapshot gets one error reply. The run stops with no clean stop
  marker. The still-open guard answers every request with the stop,
  even the earlier one that released an order.
  Over the socket, a clearance under the adapter's name is refused by
  the identity check whether its payload is clean or repeats a key. In
  the operator inbox, a clearance cannot be decoded if it repeats a
  field (even with an escape), adds a spelling such as `Decision_id` or
  `deciſion_id` that Go matches to `decision_id`, or repeats a key inside
  an object in `client_order_ids`. The run stops before applying the
  clearance. Nothing is recorded or delivered, and the log reads clean.
  After configuration, each success or ordinary error requires exactly
  one account state as the last decision. A second state stops the recorder
  before commit, even if the two states differ. The recorder rejects any
  refusal mark after a successful `Apply` or on an input that never records
  refusals, such as a bar. Neither the opening configuration nor a
  processing failure on such an input may include an account state.
  This applies even on an exact replay.
  In groups that need a final state, the recorder reads each account
  state using its recorded version and checks its original JSON bytes. It
  rejects repeated keys and missing required fields, even when their
  value would be `null`. It stops the whole group if any state's input ID,
  type, sequence number, event time or recording time differs from the
  recorded input. This includes applied and refused order status reports.
  The recorder also rejects a state when it and its fill entry give the
  same wrong input ID or sequence number. When a fill repeats, the state
  must identify the current input even though the report points back to
  the original.
  Times must match to the nanosecond, regardless of offset.
  Each state envelope ID must also match `account-state:` followed by
  that input's decimal sequence number without leading zeros.
  The first state must name the account and strategy in the configuration
  the engine committed as input 1. The recorder stops if that input is
  missing, comes from another source or cannot be read. It rejects
  repeated or non-ASCII keys anywhere in the configuration.
  It also stops if the derived hash or stamp disagrees with the log header
  or the strategy version cannot be read or names another strategy.
  The first state's `start` must name the committed configuration input
  by ID. Later states must keep that account and strategy and point to
  the last committed state, even when it recorded an ordinary refusal.
  Every state must come from `target-weight` and match the log header's
  configuration hash and full strategy version, including the build.
  A valid final state cannot hide an unreadable earlier state.
  An invalid payload or unsupported version stops the whole group
  before any order can be released. If a state
  marked version 2 sits between two valid version 1 states, the error
  names its exact position. The live journal keeps every successfully
  stamped decision in the stopped group, including the unreadable state.
  A resumed journal keeps only the preceding groups
  it reproduced. These checks also apply after a successful broker
  snapshot or reconciliation. A plain error alone does
  not establish a refusal. For a refused fill, order status, retirement
  or clearance that lets the run continue, the input's version 1 mark
  must immediately precede the final state and record the exact
  error text returned by `Apply`. An earlier mark in the same group
  stops recording, even if it names another input or uses an unsupported
  version. The report must say `refused` and name
  that mark. After a successful `Apply`, a report may say `applied` or
  `repeated`. For inputs that record refusals, the last decision must be
  the input's version 1 mark if a refusal stops the run, or its version
  2 mark if the engine counted the input and then failed. Neither group
  may contain an earlier mark or account state. Every typed processing
  failure must name the current input's ID and type, even on the opening
  configuration or a bar. Wrapped or joined failures must also agree
  on whether the engine refused or counted the input.
  An earlier input's mark never counts. The recorder checks every stamped
  decision, even on the opening configuration or a failed bar that needs
  no mark. The first invalid decision stops recording before any of that
  group reaches the log, even if a valid mark or state came first.
  If the engine cannot build or stamp the final mark for a counted
  fill or a refused broker snapshot, it reports both the original
  failure and the recording error. Even a release already in the
  journal stays out of the reply.
  On resume, a missing mark, invalid stamp, unreadable account state,
  wrong predecessor or wrong refusal reference stops recording even
  if the surviving records match the source.
  The new log keeps only the groups already reproduced. A recorder
  created without these checks can reproduce the same log byte for
  byte without decoding account state. If replay differs from the source, the
  recorder also names the first decision that replay omits, changes or
  adds beyond what the source log records. Resume reports that difference
  first even if the handler returns a different error or one the recorder
  cannot safely inspect. A reproduced group reaches the new log only after
  the outer handler's error passes inspection. Resume stops for a person,
  with nothing of that group written, if the outer error cannot be
  inspected, applies an input while inspected, or reports a durability
  failure or divergence of its own, if an input is applied twice or from
  inside its own Apply, or if a refusal has no text. If inspection
  reads an empty live refusal, the recorder releases and writes
  nothing, even if a decision fails to stamp. An empty refusal would
  read as a success.
  An ordinary refusal still returns just the error. If operator and Flex
  inputs went first, the reply still tells the adapter where the engine
  recorded its input.
  The test-only v1 codec compares same-run cash history references with
  the fills listed in the same state record, and with each other across
  both histories of every book basis. It rejects reuse of an input ID or
  sequence for different fills, or one fill under two inputs, anywhere in
  the record; references to an earlier log are compared the same way
  among references to that log. The same reference may repeat in several
  histories.
  The installed engine uses `NewDurableRecorder` without these checks.
  The read-only helper
  and its Python handoff are also test-only. The helper checks for gaps
  in both input and decision sequences across the whole recording.
  Through the requested input, it requires the configuration to stand
  alone and each later group to end in one state linked to its input and
  predecessor. It checks each ordinary refusal mark's stamp against its
  group and stops on a processing failure or stopping refusal.
  No running reader calls it. The first restart reader still needs the
  full version allowlist (ADR 0030 §6).
- The account state tests also cover two stops while serving the adapter
  (ADR 0030 §§1, 3). A recorded failure after counting a report blocks
  resume. A recorded refusal of a broker snapshot or reconciliation
  blocks both resume and a fresh start. The engine flushes the mark
  before replying with the refusal and writes no new account state.
  In dry-run Momentum tests, the client gets a timeout and then a frame
  error while the flush is pending. Shutdown waits for that flush to
  succeed or fail before writing the journal and exiting in error.
  A failed write or flush releases no decisions and earns no delivery
  credit even if the commit is visible. The journal keeps the full
  group when it fits.
  Paper Momentum tests check the
  [encoding limits](docs/manual/engine.md#encoding-limits-in-paper-momentum-tests).
  A refusal can fit the journal alone, fit neither recording, or reach
  both recordings even when the reply is too large to send. These tests
  use synthetic accounts. The installed engine is unchanged.
- One **engine** per account decides; a separate **adapter** carries orders
  to IBKR and answers back; a **reporter** and a **dashboard** say what
  happened; an **operator** command records the owner's approvals and
  clearances. The services run under systemd on one Lightsail server
  (`deploy/systemd/`). The owner runs `operator` by hand.
- Before a new engine build is installed, a **shadow replay** on the
  Mac mini compares its decisions with production's on copies of the
  server's durable logs (`ti-engine shadow-replay`,
  [shadow replay](docs/manual/shadow-replay.md#reading-the-result)).
  For each strategy, the newest rules version in its copied logs counts
  as current. Under current rules, any undeclared difference blocks installation.
  A candidate refusal without the required evidence also blocks it, even
  when every decision matches. If the candidate refuses a broker snapshot
  or reconciliation, replay stops at that input and fails the current log
  even if the refusal matches. Logs recorded under older rules versions
  block it only if an account has no session compared under that strategy's
  current rules, a log names no account, a configuration input or decision has
  a strategy identity difference, or the candidate's strategy identity
  was refused. An interruption before the verdict leaves no usable result.
  Every release replays the Linux program it built against committed synthetic
  logs and publishes the attested result. A nightly run builds and replays
  `main` the same way. Both require exit 0 and a single complete PASS verdict
  at the end of the report. An invalid report fails the nightly run. In a
  release it blocks `ti-release --engine`, and the six other programs still
  install without `--engine`.
- **A missing balance is unreadable, never zero.** If a reconciliation omits
  total cash or a broker snapshot omits net liquidation or excess liquidity,
  or sends the figure as `null`, the engine uses the rest of the record.
  It refuses a snapshot that leaves net liquidation out but states IBKR's
  figure at the read. It also refuses a record of either kind that repeats
  a top-level field. From Momentum 1.48.0, the engine also refuses a
  broker snapshot if an open-order row repeats a field or lists a `tw-`
  ID this run never released. Before a [Momentum fresh run](docs/manual/momentum.md#ibkr-lists-an-order-and-its-retirement),
  check IBKR and cancel working `tw-` orders or let them finish first.
  From Boost rules 1.53.0 (built, not yet installed) the engine also
  refuses a joint-account broker snapshot that lists an order it retired
  as never sent, and stops ([boost](docs/manual/boost.md#ibkr-lists-a-retired-order)).
  From Boost rules 1.50.0 and Momentum rules 1.51.0 (built, not yet
  installed) the engine refuses, before reading it, any broker snapshot,
  reconciliation, fill, order status, retirement or clearance that repeats
  a key at any depth, states a key outside ASCII or nests deeper than 9997
  levels, and stops ([engine](docs/manual/engine.md#an-input-that-repeats-a-key));
  until that build is installed, nested rows such as positions still lack
  this check on the server (`docs/manual/reconciliation.md`).
  From rules 1.46.0, refusing a broker snapshot or reconciliation stops
  the engine. Neither the engine nor the adapter will start on a log
  containing that refusal or a mark it cannot validate, and
  `operator approve -log` writes no approval from it. If recording fails,
  a readable prefix alone cannot establish that restarting is safe.
  [Stop for a person](docs/manual/restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation):
  keep the log and the adapter's pending input unchanged. There is no built
  route on from that log yet.
- **No incident sale beside a listed sell (Boost rules 1.49.0, built, not
  yet installed).** An incident's or kill-switch engagement's sale back to
  98% is withheld, CONTAINMENT REQUIRED, whenever IBKR lists any sell of
  the instrument, even one this program placed; that spends the one attempt
  and pages you to check IBKR and decide by hand
  ([the one sale back to 98%](docs/manual/states-and-kill-switch.md#the-one-sale-back-to-98)).
  The engine is installed by hand, and installing it follows the
  [rules-change procedure](docs/manual/restart.md).
- **No Boost start while a log sits in quarantine.** The engine and
  `operator approve` refuse every Boost start while the state directory's
  `quarantine/` holds any entry, and a Boost first run's command names
  `-state-dir` in full with `-out` directly in it (the approval does not
  record it). Built, not yet installed: before the
  install, the nine Boost logs set aside on 2026-12-24 move to an evidence
  folder ([A log set aside in quarantine](docs/manual/restart.md#a-log-set-aside-in-quarantine)).
  Also built, not yet installed: a `-resume`, Boost or IRA, refuses while
  `quarantine/` holds a log of the resumed run's start that continued it
  (or ends in a clean stop or a torn tail), and an IRA `-resume` refuses on
  any entry not shown to hold nothing beyond the resumed log.
- **The adapter needs readable cash for both post-close comparisons.**
  At [book selection](docs/manual/ibkr-adapter.md#the-book-basis) the
  adapter stops before staging the batch if either book has missing, null
  or unreadable cash, or the snapshot lacks its paired reconciliation.
  A stated zero counts. A reconciliation must explicitly list which
  components were unreadable (`[]` if all were read), and readable cash
  must name USD, the account's currency, without a second spelling of
  `currency`.
  An older approval cannot replace a defective book. Before delivery
  or replay, the adapter walks afresh every linked log it needs (back
  to both bases and each named order's release), and stops for a
  person before any retry or resume; that includes a first snapshot
  committed while its reconciliation is still queued. After checking
  the outbox, the adapter checks any pending fill for repeated fields,
  then verifies its version, fields, account and execution ID before
  resuming delivery or replaying the fill
  ([manual recovery](docs/manual/ibkr-adapter.md#the-book-basis)).
- **Before delivery resumes, the adapter checks past settlements** in
  `PENDING_FILE.run-ended`. It stops if an ID appears twice in the recorded
  outbox entries, appears as both an input and an outbox entry, or names
  different inputs. Each later line for the same input and run must add an
  outbox entry or name a set-aside text new to that input.
  If a line already settles an earlier run's pending status report or
  fill as its input, [startup stops for a person](docs/manual/redelivery.md#an-interrupted-report-settlement)
  before refreshing the book basis, resuming delivery or contacting IBKR.
  `resolve --run-ended` refuses a repeat of that interrupted settlement
  for any run, changing nothing. Keep the adapter stopped and
  [reconcile by hand](docs/runbooks/reconciliation.md).
  [Re-delivery](docs/manual/redelivery.md#who-runs-the-commands) explains
  the checks on past settlements. The command
  also refuses, changing nothing, a pending file that is there but holds
  no input object (`null` included) or cannot be read as JSON, a
  pending input whose `type` is not a string, a run record
  (`PENDING_FILE.run`) that is not a regular file (a link, dangling or
  not, a FIFO or a folder), and a settlement too deeply nested to write or
  read back. Before writing, the command checks a depth limit of 64 levels
  for the pending input, each entry from the initial outbox read and each
  quoted set-aside text, and 66 levels for a saved `.run-ended` line.
  It also refuses if that initial read fails or it cannot format a
  set-aside notice, encode it as UTF-8 or encode the masked notice for
  both standard output and standard error. The depth check excludes the
  locked reread when striking entries and the existing `.outbox.set-aside`
  file. While an input is pending, `resolve --run-ended` refuses without
  changing anything if it cannot read an existing `.outbox.set-aside` file,
  or if that path is not a regular file (a link, dangling or not, a FIFO
  or a folder).
  The run record must give a nonempty run ID without leading
  or trailing whitespace and a bare log file name. If the waiting input's
  record names a log the command inspects, the run IDs must match.
  A mismatch stops `resolve --run-ended` before any settlement write.
  Only a missing pending file counts as an input already cleared.
  The command appends the line it encoded before setting anything aside.
  Before settling, the owner's `resolve --run-ended` command checks any
  outbox copy under the waiting input's ID against its source and contents
  and never sets that copy aside, even with `--set-aside-malformed`.
- **At startup the adapter checks saved margin readings, broker snapshots
  and account snapshots** before retrying, moving or removing inputs. It
  checks the pending input, the entire outbox and this run's whole staged
  batch if any part remains to queue. A zero in a readable margin balance,
  an unsafe margin ratio, IBKR's unset marker in a saved figure (an account
  snapshot's net liquidation, settled cash or total cash included), a
  reading it cannot judge, or an input whose ID ends as the extra full
  snapshot's do but which is not one of its two inputs as the adapter writes
  them (nor a retirement as the adapter queues one), or a margin reading
  in a stream batch, stops the adapter with the files intact.
  Startup also stops if the pending file changes between reads or a
  pending margin reading, broker snapshot, account snapshot or reconciliation
  repeats a field (even when the last value looks safe), states two names
  that differ only in case in any of its objects, or states a number more
  exactly than the adapter can hold. If the adapter cannot verify the
  pending ID, or cannot read a release the engine logged for it, check IBKR
  for any order the input released.
  Each turn checks the saved pending input and outbox before cleanup or
  sending. The adapter also checks every line of each part it reads from
  the staged file just before adding it to the outbox. Both checks allow
  a readable zero. A staged refusal keeps the whole part out of the outbox and
  preserves the files from that check onward. The first part built from
  a fresh read can be sent that turn. The next turn checks fresh entries
  still pending or queued. If either check fails with an input pending,
  the stop says to check IBKR for orders that input may already have
  released. If the adapter cannot read the delivery record at startup,
  check IBKR for those orders even if no warning appears.
  Before queuing the first part, the adapter checks the whole stream
  file for ID endings [reserved for the extra full snapshot and its
  reconciliation](docs/manual/market-data.md#a-file-the-adapter-would-refuse).
  The IRA data job checks before listing the file too.
  Before replay or delivery, the adapter also checks that every stream
  envelope in the outbox names one run folder in `correlation_id`, spelled
  exactly that way. A pending stream input and its outbox copy under the
  same ID must name the same run. If either check fails, it stops with the
  [saved files intact](docs/manual/market-data.md#what-happens-to-the-file),
  even without a streams folder.
  When a fresh run drops an earlier run's stream batch, the adapter
  logs `struck off unsent` only after removing the queued inputs. If the
  outbox lock refuses the write, it logs `still queued` and stops for a person.
  **Startup stops for a person if any pending input file is present
  alongside a queued margin reading or urgent snapshot input.** Even
  a matching copy stops cleanup before replay or release of held reports.
  On later turns the pending ID stays for replay. At startup and on
  each turn, cleanup refuses margin readings with a retirement ID, run
  tag or stream envelope. Before dropping anything it checks every
  remaining candidate that `.run-ended` names against that record, as the
  drain does, before reading the log, and then checks the candidates
  against every commit under their IDs in this run's log. A settlement
  match never skips the commit check. A disagreement with either (a
  commit's even one hidden by rounding), a lone surrogate in a checked ID
  or in `.run-ended`, an unreadable or malformed `.run-ended`, an
  unreadable log or a broken record hash chain stops cleanup with nothing
  dropped. Otherwise one write removes committed
  copies and unsent entries together.
  If `.run-ended` names the ID of a pending input awaiting the current
  run's reply, the adapter stops for a person before replaying that input.
  Before replay, it checks the pending ID and every input and outbox ID
  in `.run-ended` for lone surrogates that the engine would replace.
  The adapter checks every queued batch member's ID before comparing
  settlements or dropping a batch. The drain also checks the chosen
  entry's ID and the settlement IDs, even with no input pending.
  A lone surrogate stops the adapter for a person.
  See [the adapter manual](docs/manual/ibkr-adapter.md), “The margin ratio”.
- **A fresh warm-up stops at a settled market-data input missing from
  this run's log.** When the drain selects a stream entry under a settled
  input ID in `.run-ended`, both copies must identify the same supported
  market-data kind. The queued envelope's payload must verify against its
  own hash and the envelope must match every settlement apart from five
  [run and send fields](docs/manual/redelivery.md). A corrected close,
  a different instrument list or a warm-up start that changes the
  adjustment base stops the adapter. So does an encoder change that
  alters payload bytes and their hash, even for equal decoded data.
  For this run's stream, the adapter verifies the log's record hash
  chain and requires exactly one committed input under that ID with
  matching content. Even two identical commits stop the adapter with
  the entry queued. Before dropping an earlier run's batch, it checks
  every copy named in `.run-ended`. If an earlier batch or one with
  mixed run tags holds a settled stream input, the adapter stops with
  the outbox and delivery record unchanged.
  The developer clears these stops under
  [market-data recovery](docs/manual/market-data.md#what-happens-to-the-file).
  The owner chose delivery of the current copy to a fresh run on
  2027-01-02. Until that is built, a missing commit still stops the warm-up.
- **Before handing over any order**, the relay checks that every decision
  in the engine's reply is an object with a non-empty text `type`. If any
  decision fails this check, the relay refuses the whole reply and keeps
  the input pending.
- The joint account's [**margin alarm**](docs/manual/states-and-kill-switch.md#the-margin-cushion-alarm)
  watches IBKR's Excess Liquidity as a share of net liquidation. The alarm
  is urgent below 20%, warning from 20% to below 40%, and clear at 40% or
  higher. A reading with net liquidation of zero or less is urgent immediately,
  even when the market is closed.
  The adapter tries to send a margin reading every 5 minutes while the market
  is open. Each reading affects only the alarm (ADR 0026, note of
  2026-12-15). This adapter is on the server since 2026-12-16, but it sends
  no reading until an engine on rules 1.36.0 or later is installed there;
  until then the alarm sees only the full account reading, normally after the close.
  **Silence alone cannot trigger the alarm.** After at least 30 minutes
  without a reading, `no-reading` requires a full snapshot showing the
  market open and either figure unreadable. When an intraday reading turns the
  alarm urgent and the last full snapshot is too old to size the sale back to
  98%, the adapter takes **one extra full snapshot at once**, so the sale can go
  during the session (`docs/manual/ibkr-adapter.md`, "The extra full snapshot
  for an urgent sale"; its adapter part is on the server, and it waits for
  the next engine, on rules 1.40.0 or later).
- A queued retirement is **checked at IBKR again before it is sent**; one
  IBKR shows stops the adapter at every start until `--sent` (built, not
  yet installed; `docs/manual/ibkr-adapter.md`, "A queued retirement is
  checked at IBKR before it is sent").
- The adapter **sends an order only on a recent passing clock check**: IBKR's
  server time, answered on the current link within the last 60 seconds and
  within 5 minutes of the server's clock. Without one the order is held,
  never sent, until a fresh check passes or the pre-close cut-off retires
  it; a hand-over by which IBKR's answer is more than 2 minutes old sends
  nothing and stops for a person (ADR 0026; `docs/manual/order-lifecycle.md`).
- An account read at a start or reconnect that IBKR answers without the
  positions or the cash, with **no order due**, makes the adapter **wait and
  read again** (1, 5, 15, then every 30 minutes; nothing is sent meanwhile)
  rather than stop; the reporter pages once after 60 minutes, or at once
  for a delivery waiting behind it. With an order due it stops after three
  incomplete reads in a row. During the nightly restart it waits and tries
  again afterwards (ADR 0025, amended 2026-12-14; `docs/manual/ibkr-adapter.md`).
- **Reconciliation** checks each engine's book against IBKR at each market
  data delivery, normally the next morning. Once the engine has a book,
  the adapter also sends a reconciliation at each start and reconnect
  and with the extra snapshot for an urgent sale (ADR 0019).
  The Flex reader (`ti-flex@`) reads IBKR's statement
  each weekday morning, and the deposits and withdrawals it records explain
  cash moves the engine did not make, and so do the interest and fees it
  records. A separate observation file (`<ledger>.account-capabilities.json`)
  records IBKR's Account Capabilities (built, pending installation). It has
  no effect on orders.
  The reader can also record dividends and withholding tax in a file of
  their own, behind a switch that stays off until an engine that reads them
  is installed. The file decoder and the mapping to `account.dividend`
  are built but disconnected. Neither engine reads the file. Boost and
  Momentum strictly decode and still refuse every `account.dividend`,
  so Flex dividends cannot explain cash yet. The IRA's cash is
  compared to the cent. The joint account's is not yet: its engine can compare
  it, but its adapter still sends an account snapshot without cash. A
  cash-only difference can wait for Flex without changing the account's
  state ([`pending-cash-read`](docs/manual/reconciliation.md)). While it
  waits, less cash than the book refuses every buy, and more cash is left
  out of buy sizing. If the sum of pending increases overflows in cents,
  Momentum leaves no buy budget at all, even after later sale proceeds,
  and records each buy as skipped. A bounded difference that remains unexplained
  makes the account Degraded. It stops buying until the owner reviews
  and clears it. A difference that cannot be checked or bounded halts it.
- **IB Gateway** runs twice on the server: `ti-gateway` for the joint login
  and `ti-gateway@trad-ira` for the IRA login. A non-secret selector (`joint`
  or `live`) names the login the first one uses. Each Gateway has its own
  encrypted login file. At startup the joint Gateway stages only the login
  the selector names, and the IRA instance ignores the selector and stages
  only its own login, each into that instance's own runtime directory.
  Separate service directories keep their state apart, and the IRA instance
  uses a fixed display (100) while the joint Gateway picks one
  automatically, so neither collides with the other by accident, but the two processes share a service user, so this is not a
  security boundary between them ([manual](docs/manual/server.md#the-traditional-iras-gateway)).
  If another login displaces one, it takes its IBKR session back and pages once. Each listens on every
  interface, and a port guard (`ti-gateway-guard.service`) lets only the
  server itself reach its API port.
  Each waits out IBKR's nightly reset and scheduled maintenance, and a
  **healer** can restart it once after a scheduled window if the connection
  stays down and its safety checks pass. If IBKR's servers are unreachable
  from a logged-in Gateway, do not restart it or start its adapter by hand.
  Read that Gateway's healer journal, wait for the healer during a scheduled
  window and otherwise stop and tell the developer. Even if the loss lines
  disappear, reminders keep this advice until the incident closes or IBC
  shows the Gateway is logged out.
- **Alerts** go to a private issue tracker and a phone. Capital-safety
  alerts reach the phone at once; operational ones (a unit down, the
  Gateway logged out) reach Pushover only when a session is near by default.
  The exception is a failed-unit page the reporter cannot record because it
  cannot lock or read `unit-failures.json`: that page goes to every channel, routed
  as near ([maintenance windows](docs/manual/alerts-and-dashboard.md#maintenance-windows)).
  The reporter saves a unit's recovery before every try at closing its
  incident. If that save fails, nothing is closed, the check fails and
  other pages still go out with a warning. If the unit recovers before any
  channel has a recorded send of its failure page, the reporter marks the
  episode over and sends “failed and recovered” once under the
  [usual paging rules](docs/manual/alerts-and-dashboard.md#paging-invariant),
  keeping the episode until a phone channel takes the page (an issue alone
  keeps it owed). A failure hook with no working channel still records the
  failure, so a recovery before the next check pages it too.
  If the reporter cannot save a Gateway outage start, it skips grace and
  any configured duration delay. If a scheduled window is removed or a
  reset wait ends early, the reporter moves the saved end time back to
  the first check that finds the hold has ended, and a `TI_ESCALATE_AFTER`
  duration counts afresh from that check. Detection grace, the default
  `session` restriction and any later window or hold still apply.
  If the reporter cannot save the restart baseline, the check fails.
  [Check the Gateway unit by hand](docs/manual/server.md#the-gateway-is-logged-out)
  until saves work again. A page can repeat at every eligible check
  until its delivery is saved. Saving corrected
  delivery times restores the reminder interval immediately, even for
  channels still waiting to send in that check.
  Acknowledge each [save warning](docs/manual/alerts-and-dashboard.md#paging-invariant)
  by hand. A damaged count in the clock or Gateway record still lets the
  check run and page; the count is kept and the firing fails afterwards
  ([what to do](docs/manual/alerts-and-dashboard.md#the-reporter-itself)).
  For Boost's automatic sale back to 98%, a
  refused venue report cannot mark the sale as filled or failed when
  the reporter has the engine's verdicts. Without them, a marked
  cancellation still raises a failure alert with no remaining quantity. The
  urgent warning tells you to check IBKR before selling by hand. The
  [failure alert](docs/manual/alerts-and-dashboard.md#what-triggers-an-alert)
  counts accepted late fills. A fill naming no order released in this
  log puts every sale already released in doubt, even if an approval
  names the order. When the count is uncertain, the alert gives only
  the verified fill quantity, omits the remainder and warns that the
  engine may have counted more. If the journal's orders cannot be
  verified, the dashboard names each sale whose outcome is unknown
  and the reporter pages that it cannot read the log.

`docs/architecture.md` draws the boundaries, `docs/adr/` records architecture
decisions, `docs/live-trading/plan.md` is the owner's plan and its gates, and
`docs/runbooks/` are the step-by-step procedures (for example the first
dry-run day, [first paper order](docs/runbooks/first-paper-order.md),
[a restart mid-rebalance](docs/runbooks/missed-rebalance.md#a-restart-mid-rebalance),
Gateway login and halted account).

## What runs on the server

The server is an AWS Lightsail Ubuntu host on the 4 GB plan, reached only over Tailscale. It
runs one engine per active account, each in its own mode. It has eight Go programs
(`ti-engine`, `ti-reporter`, `ti-dashboard`, `operator`, `journal-query`,
`ti-gateway-start`, `ti-gateway-heal` and `universe-rank`), the Python IBKR
adapters, the `ti-flex@` Flex readers and the ntfy server. Boost uses
`ti-adapter-boost.service` and the IRA uses `ti-adapter@trad-ira.service`.
Their data jobs use `ti-data.service` and `ti-data@trad-ira.service`, respectively.
Provisioning also enables the Roth data and reporter timers. The data job
waits for the first run. The reporter skips the log until then. The owner
enables `ti-memory.timer` for a measurement week.

Pushover carries short pages with the title, what to do and the
alert key. Read the full text on the project's own ntfy server or, for alerts
it lists, the dashboard. The private GitHub alerts repository gets a redacted
copy. The daily summary goes to ntfy. Only the Boost reporter pings
Healthchecks, after a clean check.

One reporter fix awaits installation. If GitHub delivery is set aside (a
damaged repeat count, or its token missing) or a firing stops part way while
a history, restored-log or incomplete-read alert clears, the reporter
[remembers to close the old issue](docs/manual/alerts-and-dashboard.md#alerts-as-github-issues)
once GitHub works, so a recurrence can open a new one. If it cannot first
save that the alert cleared, it leaves the issue open for a later firing to
close. A damaged close-retry count is set to 0, not removed, to keep that
close.

**The data job in the daily summary (built, not yet installed on the
server).** Each account's summary says when its data job last ran, whether it
succeeded and the newest session on file, or that the result is unknown when
systemd cannot be read
([alerts and dashboard](docs/manual/alerts-and-dashboard.md#the-data-jobs-line)).
It is information only and pages nothing. Each account's dashboard card
shows when the last run ended and whether it succeeded, but not the
sessions: the dashboard reads no journal (built, not yet installed on the
server).

**Flex token reminders (built, pending installation).** The reporter uses
each paper login's [expiry date](docs/manual/reconciliation.md#flex-token-expiry)
in `reporter.env` to warn weekly from 30 days out and page once in the
last 7 days under the operational paging policy.

**Maintenance never holds a near-session trading failure (built, not yet
installed on the server).** A maintenance window holds only operational
failures. A failed engine, adapter or Gateway service while a session is near
pages at once and stops the outside heartbeat, even inside a window
([alerts and dashboard](docs/manual/alerts-and-dashboard.md#maintenance-windows)).
A wider rule, no heartbeat ping while any capital-safety incident is open, is
not built yet.

**A release closes only a window it can confirm (built, not yet installed on
the server).** `ti-maintenance end --id` reads the marker only when it is a
regular file. A symlink, folder or FIFO there, or a lookup that fails for any
reason but "not found", makes it refuse with "could not look up ... to close
window" and fail, so `ti-release` says the window could not be closed instead
of reporting success. No marker, or no marker folder, still means nothing to
close ([server](docs/manual/server.md), "Installing a release").

**Release output (built, not yet installed on the server).** Before taking
the install lock, marking an engine install or opening a maintenance window,
`ti-release` writes a line to standard output. If the write fails, the install
or rollback exits 1 with `nothing replaced`. If the reader goes away later,
failed progress messages do not interrupt the swap, recovery or recording
the result. If an `ALERT` or `WARNING` cannot be written to standard output,
`ti-release` tries standard error for that line. Check `sudo ti-release --status`
if you lose the output.

After a put-back attempt, `ti-release` tries to close its window (within
`TI_RELEASE_CLOSE_WAIT` seconds, default 25, or 5 seconds more if the close
ignores the stop) and remove its lock. Its final line on standard error
names a close that failed (`ALERT: the maintenance window could not be closed`) or a lock it kept
(`ALERT: the release lock could not be removed`). Output that is closed or
has no reader during that close and removal does not cut them short, and a
hang-up or stop signal during the close does not cut the cleanup or the final
line. `ti-release` now needs `timeout`, which the
server has; without it nothing is installed ([server](docs/manual/server.md),
"If a release fails part way").

**Engine recovery checks a record of what was kept (built, not yet installed
on the server).** Each `--engine` install now writes `engine-set` last in its
engine snapshot, giving the digest of the engine, `operator` and BUILD it kept
(or `absent`). After a failed `--engine` install or `--engine --rollback`,
recovery puts them back only when every file matches that record and its
checksums.txt agrees with it; otherwise
it leaves the installed engine, `operator` and BUILD as they are, keeps the
install unfinished and says the build
`could NOT be put back`. A snapshot from an older `ti-release` has no record:
recovery refuses it (roll forward with `sudo ti-release --engine <tag>` at the
approved fresh run), and `--status` shows `engine before last --engine:
invalid` until the next `--engine` install. The new snapshot is built in
`.engine-before/initial.new` and replaces the one from before only when it is
whole and on disk, so a copy that fails leaves the old snapshot as it was and
installs nothing; never restore by hand from `initial.new`
([server](docs/manual/server.md), "If a release fails part way").

**`--engine` rechecks the engine snapshot after the maintenance wait (built,
not yet installed on the server).** An `--engine` install or rollback records
which `.engine-before/` entries it found, and their identities, when it
starts. It checks them again after the wait for a window, before removing
`pending` and at the start of recovery. A change found before the install
installs nothing; any change keeps `pending`, and the run names no retry: run only `sudo ti-release --status`
and have the owner check `.engine-before/` against the installed engine
([server](docs/manual/server.md), "The engine snapshot").

**The heartbeat ping needs fresh clock evidence (built, not yet installed on
the server).** The Boost reporter pings Healthchecks only after reading a
passing clock check under 150 seconds old from the host clock record, under
its lock (waiting up to 50 seconds for another reporter); otherwise it logs
one "heartbeat withheld" line and sends no ping
([alerts and dashboard](docs/manual/alerts-and-dashboard.md#maintenance-windows),
"The clock at the ping"). Just before the ping it also makes up to 10 tries,
each without waiting, over at most 4.5 seconds, at the unit-failure record's
lock, holding nothing between them, and withholds the ping when the lock stays
busy, the record shows a failure recorded during the firing on a unit it
sampled healthy, the record went missing during the firing, or a failed unit's
maintenance hold does not stand at the ping ("The unit record at the ping").

**Phone masking is built but not yet installed on the server.** Once installed,
the reporter will mask IBKR account numbers on ntfy and Pushover, including
numbers immediately after an escape such as `\n` in a quoted order ID.
It also masks a number after a quoted literal backslash, so
`bad\\u0007` becomes `bad\\[redacted]`.
It checks account shapes without regard to ASCII case, even inside delivery
IDs and even when the journal names another account or was never read.
This includes live IDs (`U` and at least four digits), paper IDs (`DU` and
at least four digits, or `DU` or `DF` and at least five letters or digits
including a digit) and one or two letters followed by five to nine digits.
Overlapping matches can hide surrounding letters too.
The one exception is the 32-digit systemd invocation ID that ends a failed
unit's key, which is random hex and not account data, so the key stays readable.
It replaces any key containing a detected number with `[redacted]`. It may
also hide surrounding text when keys overlap or an escape sits beside a
redaction. For a repeating alert,
[find the full key on the server](docs/manual/alerts-and-dashboard.md#account-numbers-on-the-phone)
to acknowledge it.

A watchdog that restarts networking when the primary network interface fails
and a page when CPU steal stays high also await installation. So does the
reporter update that pages when a broker listing blocks approval from Boost's
history. So does the reporter update that saves a clock-step correction of
a channel's start time when every channel is unavailable or `run.env` can't
be read, and flushes a zero start time to disk again before delivery
([server](docs/manual/server.md), "After a clock step"). So does the
reporter update that still delivers every alert, marked "Reporter state not
saved.", when a clock-step correction or another write of its state file
before delivery fails, instead of sending nothing (built, not installed;
[server](docs/manual/server.md), "After a clock step"). So does the
reporter update that moves a channel's saved send time ahead of the clock
back to the clock, so a reminder is not put off by a clock step, and sends
a moved reminder at once while its state file can't be saved (built, not
installed; [server](docs/manual/server.md), "After a clock step"). So does the
reporter and dashboard update that keeps an order "released (send requested)"
when the engine refused its retirement. Once it is installed, if a mark
cannot be checked on a day with a recorded retirement, the daily summary and
dashboard will warn "Retirements not read". An order retired that day may
then show as released or be missing. If a mark says the engine failed on an
input, that update pages instead of sending a summary. Boost's routine
"order ... retired" message is also built and not yet installed in its new
wording: it says the order may have reached IBKR and asks you to check IBKR
open orders and executions by orderRef, instead of saying it was never sent,
and the phone asks every account for that check first
([order lifecycle](docs/manual/order-lifecycle.md)). When something goes wrong, start with
`docs/runbooks/halted-account.md`.

The eight Go programs are built as tagged GitHub releases (an annotated
`v*` tag on main, `.github/workflows/release.yml`). A merge that changes a
file other than `*_test.go` directly in a Go package one of them uses,
`go.mod`/`go.sum`, or the [release replay's logs, declarations or scripts](docs/manual/shadow-replay.md#in-the-release-and-nightly-on-main)
gets the next patch tag automatically
(`.github/workflows/release-tag.yml`, which then starts the release build on
the tag). Changes only to docs, tests, Python outside the release replay or
other scripts get no tag. The change is read since the highest version tag in the merge's
history. With no version tag in its history a merge gets tagged
whatever it changed, with the usual next patch tag, v0.1.0 if there is none.
The next run picks up changes a dropped or failed run missed. A rerun
can start a missing release for a tag it already created. A file a
program embeds (`//go:embed`, subdirectories included) counts as a change to
it. A merge that needs no tag retries the last version tag's release if it
is missing and no release run is in progress.
A failed "Release" run opens or updates one issue in
this repository; the manual's "When a release fails" says what to do. A release
whose shadow replay says FAIL is still published and opens or updates an issue
of its own. Its engine and `operator` are held back. A version
tag that is lightweight or not on main stops the tagging, naming it, until
the owner deletes it.
Releases are installed on the server with
`sudo ti-release vX.Y.Z`. A plain `sudo ti-release --rollback` puts back
the non-engine programs changed by the last install. `ti-release --status`
says which release each program is on.
`--auto-only` installs only the `auto` class below. To change the engine
build, use `--engine` at an owner-approved fresh run with all engines
stopped. It brings `operator` along. Even without `--engine`, the installer
can restore the installed engine's own `operator`, which writes the approval
the engine reads. If the source check fails, `--status` reports `UNPROVED`.
When repeating a tag, `ti-release` prints a repair command only for a kept
program that matches its recorded checksum. Otherwise, follow the
[manual repair guidance](docs/manual/server.md#upgrading-the-programs).
The first release installed on the server was
v0.1.68, on 2026-12-17, without `--engine`; until the first `--engine` install,
the engine and `operator` stay on the hand-installed build. Nothing installs
releases automatically, by the owner's decision of 2026-12-17: each install is
a command someone runs, by group. `ti-release --programs`
is the one list of what a release carries, each program with its install
class: `auto` (`ti-reporter`, `ti-dashboard`, `journal-query`, `universe-rank`),
`weekend` (`ti-gateway-start`, `ti-gateway-heal`) or `engine` (`ti-engine`,
`operator`). The Python adapters and the data jobs still install with `provision.sh`
(`docs/manual/server.md`, "Upgrading the programs").
`provision.sh services` and `ti-release` share an installation lock.
On a release-managed server the services step skips the engine pair and
any other Go program the installed release carries. For any staged Go
programs it selects, even helpers, it requires a valid
`BUILD` and the `checksums.txt` manifest `deploy/build-engine.sh` writes
beside it. `BUILD` and each selected program must match that manifest.
A missing selected program listed there stops the whole install, the
data step included. A `dist/` built before the manifest existed stops every
services run that would install a Go program from it, the data step
included: rebuild it, or, to install only `ti-data` or the unit files, take
its older Go programs and `BUILD` out first. A data-only install from a
folder with no Go program needs neither file.
Before using the new services step, reinstall `ti-release` from the same
checkout with `sudo deploy/release.sh --install`
([Installing a build](docs/manual/server.md#installing-a-build)).
Both installers hold a kernel lock (`flock`) on
`/opt/trend-investing/releases/.install.flock` for their whole run (a child
process still running keeps it until it exits), so a second one refuses even
after a stale-lock takeover. An installer that finds its lock taken over stops
at once with `lost the install lock before publishing NAME; NAME unchanged`:
it changes nothing more in `bin` or the release records, puts no build back
and leaves every marker, so finish by hand with the runbook
([Installing a build](docs/manual/server.md#installing-a-build)).

## Quick start

Use Go 1.27.5 (the exact version in `.go-version`). Make sets
`GOTOOLCHAIN=local` so Go fetches no other toolchain. Use Python 3.12
with pip and venv. If `python3` is another version, set `MUTATION_PYTHON`
to the Python 3.12 executable for `make mutation`. The checks also use
Perl, `timeout` and the shellcheck version pinned in `.github/workflows/ci.yml`.
The local lint fails and links the pinned release if yours differs.
The rehearsal needs Docker and downloads its installers. Its data build
requires a clean checkout by default.

```sh
make check          # format check, vet, staticcheck, golangci-lint, the comment-standard check,
                    # race tests, coverage, govulncheck, go mod tidy -diff and go mod verify,
                    # build, ruff, shellcheck and the adapter suites (with the whole-day scenarios on
                    # one clock), research-test, deploy-test and tests of the check,
                    # mutation and release scripts
make mutation       # mutation testing of the order path (slow; weekly in CI, not in check)
deploy/rehearse.sh  # the first dry-run day, the switch to paper on a fake Gateway and a synthetic IRA month
```

Run the rehearsal before merging changes to provisioning or the rehearsal
itself. Neither CI nor `make check` runs it. If the synthetic IRA month
stops before connecting, see [Momentum dry-run step 5](docs/manual/momentum.md#starting-the-traditional-iras-engine-in-dry-run)
for the configuration and log checks.

`docs/development.md` holds the engineering rules, including the
source-comment standard and strict test-first development.
`make check` runs under one temporary folder per worktree, `/tmp/ti.` and a
short hash of the worktree's path, emptied at the start and the end of each
run; the empty folder is kept, so a later run keeps `go test`'s cached
results. A second `make check` in the same worktree while one is live is
refused (`docs/development.md`, "Local checks").
`CONTRIBUTING.md` covers the toolchain. On `main` and ready pull requests
that require the full suite, CI splits `make check` across parallel
amd64 jobs. It checks that each test in `make deploy-test` belongs to
exactly one of nine shards. It also runs
the Go and adapter suites on arm64. On both architectures, CI splits
`cmd/engine` into [five shards balanced by measured test time](docs/development.md#sharded-go-tests)
and gives each shard its own runner. When a shard's tests pass but take
more than 10 minutes, the job log and a GitHub Actions annotation ask for
a rebalance or a split of the slow test. Through 12 minutes, the annotation
is a warning and the check stays green. Over 12 minutes, the annotation is
an error and the check fails. A shard whose tests fail gets the ordinary
failure report.
The runner warns about unmeasured tests and gives each the 90th percentile
of measured times in the listing, or one second if that percentile is
zero or no listed test has a timing.
On amd64, CI merges the shards' coverage with that of the other packages
before checking the floor.
Each of the nine [deploy shards](docs/development.md#deploy-shards) has a
25-minute timeout, and a shard over 12 minutes gets a warning annotation on
the run while the check stays green.

Drafts run `go-amd64` (including `manualaudit` and `coverageaudit`),
`workflow-and-shell-lint`, `rule-surface-append-only` and `go (draft)`.
Marking a draft ready starts a fresh [CI run](docs/development.md#what-ci-runs)
with the required `go` check. A ready docs-only pull request
also runs all nine deploy shards and `deploy-amd64` to check the runbooks.
Both drafts and docs-only runs skip the engine shards, their summaries,
the coverage floor, `marketdata-amd64` and `go-arm64`. A ready pull request
runs the full suite for an uncertain diff, any change under `docs/manual/`
or `docs/runbooks/`, and any filename starting with `README` at any depth.
See [CI checks before a merge](docs/manual/ci.md) for the other exclusions.
CodeQL's `Analyze (go)` runs separately.
CI also runs `make mutation` once a week ([mutation testing](docs/manual/mutation-testing.md)).

## Safety

This software is under active development. It must not be used to place
live orders until the paper-trading and limited-live readiness gates in the
plan are explicitly satisfied. The engine and adapter refuse live trading.
In this build the engine's service output, the
[shadow replay](docs/manual/shadow-replay.md#what-it-never-prints)'s report
and errors, and the operator tool's
[inbox receipts, flag diagnostics and errors](docs/manual/operator.md#checking-the-switch)
replace JSON `account_id` values with `<account>`. Elsewhere they keep the
last two characters of a recognised account number, as in `<account …01>`.
Upper-case account shapes match both whole words and IDs inside longer
words. Lower- and mixed-case matches start with a paper prefix (`du` or
`df`, with letters allowed before the first digit) or `u` followed by at
least seven digits. The mask checks word
starts, including after a literal backslash or an escape. A malformed
escape can hide the whole run even when text follows a lower-case live
number. Check file names before sharing output. The mask preserves valid
inbox timestamps even after a backslash. After `build ` it keeps 40 hex
digits, or 7–11 only if the upper-case value has no account shape.
In recognised contexts it keeps labelled `sha256:` digests, full commits in
Boost and Momentum strategy versions, and the fingerprint of a dirty build
stamped from a hex commit or a `vMAJOR.MINOR.PATCH` release tag. A first-run
approval hash or delivery key needs a real UTC start time. Ambiguous
backslashes can still cause masking.
The inbox files, private refusal notes and durable log retain full identifiers.

Keep real account IDs, credentials and market data out of this repository.
The fixtures are synthetic. The server's secret files are encrypted on disk
and unlocked into memory after each boot (ADR 0028).
