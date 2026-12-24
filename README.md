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
| Traditional IRA | [**Momentum**](docs/manual/momentum.md) ranks qualifying US stocks each month by their adjusted return from 252 sessions ago to 21 sessions ago. It picks up to 25, highest return first, with at most three per labelled sector. The bond sleeve grows with the owner's age. Buys spend the month's sale proceeds at once, settled or not (plan decision D5), and keep 1% of the account in cash so No Borrow Margin is never crossed. The owner chose fractional shares (plan decision D7-F), but IBKR refuses fractional orders sent through its API, so for now every order is in whole shares (ADR 0026) | On IBKR paper trading since 2026-11-30, after a dry run and the IRA's own paper gate, under its own Gateway (`ti-gateway@trad-ira`) and its own adapter (`ti-adapter@trad-ira`). Its first month-end rebalance was sent and filled on 2026-12-01. The real IRA is a cash account, so before it goes live the owner must settle whether its buys may spend unsettled sale proceeds there. The Roth IRA is on hold (owner decision of 2026-11-03). Provisioning supplies its dry-run template and enables its data and reporter timers. Its engine and adapter stay stopped |

The research that found them is kept. The edge search that produced Boost
and Momentum stays live in `research/edge-search`. The earlier lines, a
source-verified **Turtle** control adapted to stocks, a rules-based
**Sublime** control and futures tests, found no edge and are kept as history
in `research/history` (its README gives each one's result). Turtle and the
LEAN backtest path built for it are retired (ADR 0029): the git tag
`turtle-final` keeps all of it; `docs/running-a-backtest.md` says what the
tag lacks. The LEAN adapter, the backtest command, its run registry, its
fill simulator and the Turtle reducer have left the live tree. So have its
Notional Account, campaign dividend, watchlist, exit order, order proposal,
Campaign progress (opened, Unit added, Units stopped, evaluated), Protective
Stop, instrument classification, universe eligibility, Setup and Signal event
payloads, which nothing live read. The rest of Turtle's event payloads, the
sizing arithmetic they are checked with and its recorded rules versions are
still here (ADR 0029, point 4).

The owner's manual, `docs/manual/README.md`, says in plain language what
each piece does, which decision backs it, and what can go wrong. Its table
"Built today and not built yet" is the one list of what is finished.

## How it is built

- **Go** owns strategy rules, portfolio risk, state transitions, deterministic
  replay and the durable log (`internal/`, pure; `cmd/` is composition only).
- The **IBKR adapter** (`adapter/ibkr/`, Python) owns live market data and
  brokerage through IB Gateway (ADR 0025). The [data job](docs/manual/market-data.md#recording)
  checks every page of Massive's bars, ticker listings, splits and dividends
  before recording them. A malformed page or a request that needs more
  than 300 pages leaves the session or action window open for retry.
  Request diagnostics identify the endpoint without printing URLs or query
  strings. If a directory sync fails after installation, the complete file
  is already in place. Check that it reads before retrying.
  The job checks individual splits and dividends when it reads the recorded
  windows for the requested tickers. At fetch and replay it checks the raw
  adjustment flag and each bar's New York date. After quarantine,
  [`ti-data --refetch DATE`](docs/manual/market-data.md#re-fetching-one-grouped-file)
  can restore one past session's grouped bars that no run has published
  yet; a day any run already published, a missing `DATA/streams`, or a
  later grouped recording is refused and stops for a person. It leaves universe
  recordings and published streams untouched. LEAN, which fed the Turtle
  backtests, is retired (ADR 0029).
- Each strategy is its own package behind one strategy interface
  (ADR 0029). The engine runs only the strategies in its one list of live
  strategies, today Boost and Momentum, and refuses any other; adding one
  is a package, a list entry and a configuration section
  (`docs/development.md`, "Adding a strategy").
- Every consequential input and output is an ordered, versioned event. Each
  engine streams its inputs to a hash-chained durable log before answering,
  and a crash resumes from that log; a run that was stopped is never
  resumed, only followed by a fresh run the owner approves (ADR 0027).
  Projections are rebuilt
  from it; there is no database.
- One **engine** per account decides; a separate **adapter** carries orders
  to IBKR and answers back; a **reporter** and a **dashboard** say what
  happened; an **operator** command records the owner's approvals and
  clearances. All of it runs on one Lightsail server under systemd
  (`deploy/`), with a rehearsal container that replays a first day and a
  month, which the owner runs before shipping a change.
- Before a new engine build is installed, a **shadow replay** has it
  re-decide the sessions in copies of the server's durable logs and
  compares each decision with production's (`ti-engine shadow-replay`,
  [shadow replay](docs/manual/shadow-replay.md#reading-the-result)).
  Under current rules, any undeclared difference blocks installation.
  A candidate refusal without the required evidence also blocks it, even
  when every decision matches. If the candidate refuses a broker snapshot
  or reconciliation, replay stops at that input and fails the current log
  even if the refusal matches. Logs recorded under older rules versions
  block it only if an account has no session
  compared, a log names no account, a configuration input or decision has
  a strategy identity difference, or the candidate's strategy identity
  was refused. An interruption before the verdict leaves no usable result.
  Every release replays the Linux program it built against committed synthetic
  logs and publishes the attested result. A nightly run builds and replays
  `main` the same way. Both require exit 0 and a single complete PASS verdict
  at the end of the report. An invalid report fails the nightly run. In a
  release it blocks `ti-release --engine`, and the other programs still
  install without `--engine`.
- **A missing balance is unreadable, never zero.** If a reconciliation or
  broker snapshot leaves its total cash, net liquidation or excess liquidity
  out, or sends it as `null`, the engine counts that figure as unreadable and
  uses the rest of the record. It refuses a snapshot that leaves net
  liquidation out but states IBKR's figure at the read. It also refuses a
  record of either kind that repeats a top-level field; a field repeated
  inside a nested row, such as a position, is not yet refused
  (`docs/manual/reconciliation.md`).
  From rules 1.46.0, a refusal of either input stops the engine. The log
  keeps the input and its refusal mark. Neither the engine nor the adapter
  will start on that log. [Keep both stopped for investigation](docs/manual/restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation).
- **At startup the adapter checks saved margin readings, broker snapshots
  and account snapshots** before retrying, moving or removing inputs. It
  checks the pending input, the entire outbox and this run's whole staged
  batch if any part remains to queue. A zero in a readable margin balance,
  an unsafe margin ratio, IBKR's unset marker in a saved figure (an account
  snapshot's net liquidation, settled cash or total cash included) or a
  reading it cannot judge stops the adapter with the files intact.
  See [the adapter manual](docs/manual/ibkr-adapter.md), “The margin ratio”.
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
  for a delivery waiting behind it. With an order due it still stops after
  three reads (ADR 0025, amended 2026-12-14; `docs/manual/ibkr-adapter.md`).
- **Reconciliation** checks each engine's book against IBKR's account every
  morning (ADR 0019). The Flex reader (`ti-flex@`) reads IBKR's statement
  each weekday morning, and the deposits and withdrawals it records explain
  cash moves the engine did not make, and so do the interest and fees it
  records. It can also record dividends and withholding tax in a file of
  their own, behind a switch that stays off until an engine that reads them
  is installed. The engine has a strict decoder for that file, but it is not
  connected: no engine input is made from a dividend yet. The IRA's cash is
  compared to the cent. The joint account's is not yet: its engine can compare
  it, but its adapter still sends an account snapshot without cash. A bounded
  difference
  nothing explains makes the account Degraded: it stops buying until the
  owner reviews and clears it. A difference that cannot be checked or
  bounded halts it.
- **IB Gateway** runs twice on the server: `ti-gateway` for the joint login
  and `ti-gateway@trad-ira` for the IRA login. A non-secret selector (`joint`
  or `live`) names the login the first one uses. Each Gateway has its own
  encrypted login file and sees only that login. If another login displaces
  one, it takes its IBKR session back and pages once. Each listens on every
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
  If the reporter cannot save a Gateway outage start, it skips grace and
  any configured duration delay. If a quiet period ends early, the delay
  still counts from the saved end of that period (a known limitation).
  If the reporter cannot save the restart baseline, the check fails.
  [Check the Gateway unit by hand](docs/manual/server.md#the-gateway-is-logged-out)
  until saves work again. A page can repeat at every eligible check
  until its delivery is saved. Saving corrected
  delivery times restores the reminder interval immediately, even for
  channels still waiting to send in that check.
  Acknowledge each [save warning](docs/manual/alerts-and-dashboard.md#paging-invariant)
  by hand. For Boost's automatic sale back to 98%, a
  refused venue report cannot mark the sale as filled or failed. The
  urgent warning tells you to check IBKR before selling by hand. The
  [failure alert](docs/manual/alerts-and-dashboard.md#what-triggers-an-alert)
  counts accepted late fills. A fill naming no order released in this
  log puts every sale already released in doubt, even if an approval
  names the order. When the count is uncertain, the alert gives only
  the verified fill quantity, omits the remainder and warns that the
  engine may have counted more. If the journal's orders cannot be
  verified, the dashboard names each sale whose outcome is unknown
  and the reporter pages that it cannot read the log.

`docs/architecture.md` draws the boundaries, `docs/adr/` records every
decision, `docs/live-trading/plan.md` is the owner's plan and its gates, and
`docs/runbooks/` are the step-by-step procedures (for example the first
dry-run day, first paper order, [a restart mid-rebalance](docs/runbooks/missed-rebalance.md#a-restart-mid-rebalance),
Gateway login and halted account).

## What runs on the server

The server is an AWS Lightsail Ubuntu host on the 4 GB plan, reached only over Tailscale. It
runs one engine per account, each in its own mode. It runs eight Go programs
(`ti-engine`, `ti-reporter`, `ti-dashboard`, `operator`, `journal-query`,
`ti-gateway-start`, `ti-gateway-heal` and `universe-rank`), the Python IBKR
adapters, the `ti-data@` market-data jobs, the `ti-flex@` Flex reader and the
ntfy server. Pushover carries short pages with the title, what to do and the
alert key. Read the full text on the project's own ntfy server or, for alerts
it lists, the dashboard. The private GitHub alerts repository gets a redacted
copy. The reporter also sends the daily summary to ntfy and pings Healthchecks.

**Phone masking is built but not yet installed on the server.** Once installed,
the reporter will mask IBKR account numbers on ntfy and Pushover, including
numbers immediately after an escape such as `\n` in a quoted order ID.
Inside longer words it masks paper IDs (`DU` followed by four or more digits,
or `DU` or `DF` followed by five or more uppercase letters or digits including
at least one digit; everything from the `DU` or `DF` to the end of the run of
capitals and digits is masked), live IDs (`U` followed by
seven or eight digits) and any account number known from this run's journal.
It replaces any key containing a detected number with `[redacted]`. It may
also hide surrounding text when keys overlap or an escape sits beside a
redaction. For a repeating alert,
[find the full key on the server](docs/manual/alerts-and-dashboard.md#account-numbers-on-the-phone)
to acknowledge it.

A watchdog that restarts networking when the server's network interface fails
and a page when CPU steal stays high also await installation, as does the
reporter and dashboard build that keeps an order "released (send requested)"
in the daily summary when the log marks its retirement refused, and says
"Retirements not read" there, on a day the log records a retirement, when a
mark in the log cannot be read: an order retired that day may then show as
released or not be listed. When something
goes wrong, start with `docs/runbooks/halted-account.md`.

The eight Go programs are built as tagged GitHub releases (a `v*` tag on main;
`.github/workflows/release.yml`). A merge that changes one of them,
`go.mod`/`go.sum`, or the [release replay's logs, declarations or scripts](docs/manual/shadow-replay.md#in-the-release-and-nightly-on-main)
gets the next patch tag automatically
(`.github/workflows/release-tag.yml`, which then starts the release build on
the tag). Changes only to docs, tests, Python outside the release replay or other scripts get no tag. The change is read since the
last version tag (a merge with no version tag in its own history is tagged
whatever it changed, with the usual next patch tag, v0.1.0 if there is none),
so a merge whose own run was dropped or failed is released by the next one,
and re-running a run that tagged but started no release starts it. A file a
program embeds (`//go:embed`, subdirectories included) counts as a change to
it. A merge that needs no tag starts the last version tag's release again if
that release run failed. A failed "Release" run opens or updates one issue in
this repository; the manual's "When a release fails" says what to do. A release
whose shadow replay says FAIL is still published and opens or updates an issue
of its own: only its engine is held back. A version
tag that is lightweight or not on main stops the tagging, naming it, until
the owner deletes it.
Releases are installed on the server with
`sudo ti-release vX.Y.Z`; `sudo ti-release --rollback` puts the previous build
back and `ti-release --status` says which release each program is on.
`--auto-only` installs only the `auto` class below. The engine and
`operator` move together, only with `--engine`, at an owner-approved fresh
run: `operator` writes the approval the engine reads, so it stays on the
engine's build. The first release installed on the server was
v0.1.68, on 2026-12-17, without `--engine`; until the first `--engine` install,
the engine and `operator` stay on the hand-installed build. Nothing installs
releases automatically, by the owner's decision of 2026-12-17: each install is
a command someone runs, by group. `ti-release --programs`
is the one list of what a release carries, each program with its install
class: `auto` (reporter, dashboard, journal-query, universe-rank),
`weekend` (the Gateway path: gateway-start, gateway-heal) or `engine` (engine,
operator). The
Python adapters and the data jobs still install with `provision.sh`
(`docs/manual/server.md`, "Upgrading the programs").
`provision.sh services` and `ti-release` share an installation lock.
Services requires a valid `BUILD`, and the `checksums.txt` manifest
`deploy/build-engine.sh` writes beside it, for any staged Go programs it
selects, even when installing only helpers, and installs only when `BUILD`
and each program match that manifest and no program it lists is missing, so
one install cannot mix two builds. A `dist/` built before the manifest
existed is refused by every services run that would install a Go program
from it, the data step included: rebuild it with the current
`deploy/build-engine.sh` first.
Before using the new services step, reinstall `ti-release` from the same
checkout with `sudo deploy/release.sh --install`
([Installing a build](docs/manual/server.md#installing-a-build)).

## Quick start

Requirements: Go 1.27.5 (the exact version in `.go-version`; `GOTOOLCHAIN=local`
means no other version is fetched automatically), Python 3 for the
adapters, shellcheck at the version pinned in `.github/workflows/ci.yml` (the local
lint fails and links the pinned release if yours differs),
Docker for the rehearsal.

```sh
make check          # format, vet, staticcheck, golangci-lint, the comment-standard check,
                    # race tests, coverage, govulncheck, go mod tidy -diff and go mod verify,
                    # build, ruff, shellcheck and the adapter suites (with the whole-day scenarios on
                    # one clock), research-test, deploy-test
make mutation       # mutation testing of the order path (slow; weekly in CI, not in check)
deploy/rehearse.sh  # the server's first day and an IRA month, in a container
```

`docs/development.md` holds the engineering rules, including the
source-comment standard and strict test-first development.
`make check` runs under one temporary folder per worktree, `/tmp/ti.` and a
short hash of the worktree's path, emptied at the start and the end of each
run; the empty folder is kept, so a later run keeps `go test`'s cached
results. A second `make check` in the same worktree while one is live is
refused (`docs/development.md`, "Local checks").
`CONTRIBUTING.md` covers the toolchain. CI runs `make check` on every pull
request that is not a draft and checks that each deploy test belongs to exactly
one of seven parallel shards. A draft runs a light set (lint and the amd64 Go
checks) and the rest when it is marked ready for review
(`docs/development.md`, "What CI runs").
CI also runs `make mutation` once a week ([mutation testing](docs/manual/mutation-testing.md)).

## Safety

This software is under active development. It must not be used to place
live orders until the paper-trading and limited-live readiness gates in the
plan are explicitly satisfied. Nothing in this repository holds an account
id, a credential, or real market data: fixtures are synthetic, and the
server's secrets live only on the server.
