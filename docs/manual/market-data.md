# Market data: fetch, record, adjust, encode

## What it does and why it exists

The engines never talk to a data vendor. A separate step, `adapter/marketdata`
(Python, standard library only), fetches end-of-day prices from Massive once,
writes each answer to a file that is never changed afterwards, and later turns
those files into the input stream an engine reads (ADR 0026, section 8). A
replay reads the same files, so it sees exactly what the live run saw and
never touches the network.

There are four stages:

1. **Fetch**: ask Massive (and, for sectors, iShares and Nasdaq) for one
   session's figures.
2. **Record**: write the answer, untouched, to one file per kind and session.
3. **Adjust**: work out split- and dividend-adjusted prices from the recorded
   raw prices and the recorded splits and dividends.
4. **Encode**: write the engines' input envelopes (one JSON line each) from
   the recordings alone.

Ranking the universe is a Go rule; nothing here ranks.

## Running it

Run from `adapter/`. Every command takes `--out DIR`, the recordings folder.

| Command | What it records or writes | Needs the Massive key |
| --- | --- | --- |
| `python3 -m marketdata universe --out DIR` | the last session's bars for every US stock, plus the list of common-stock (type CS) tickers | yes |
| `python3 -m marketdata bars --out DIR --instruments SPY,IEF,SHY` | the named instruments' bars | yes |
| `python3 -m marketdata backfill --out DIR --sessions 260` | one whole-market bar file per past session (about 54 minutes at Massive's 5 requests a minute; resumable) | yes |
| `python3 -m marketdata actions --out DIR --lookback-days 400` | every split and every dividend dated in the window | yes |
| `python3 -m marketdata fx --out DIR` | ECB reference-rate history for dividend conversion | no |
| `python3 -m marketdata sectors --out DIR` | iShares' IWV holdings file and Nasdaq's stock screener, for the latest settled session, or the first refusal if a source's vocabulary fails to map | no |
| `python3 -m marketdata encode --out DIR --first YYYY-MM-DD --asof YYYY-MM-DD --configuration-hash H --strategy-version V --run-id R --stream FILE ...` (all of these but `--asof` are required: the engine's configuration hash, strategy version and run identity come from its durable log; `--run-id` takes the run's name, the value the data job stamps on every envelope as its correlation id: the `TI_RUN` of the run that began the chain, which is its durable log's file name without `.log`, for a paper run and a dry-run first run alike. It is not the run's identity, the Run approval's ID or, for a dry-run first run, the configuration's hash and as-of time, which the job uses only to find the run's folder) | the engines' input stream (below) | no, and it never uses the network |
| `python3 -m marketdata retract --out DIR --session YYYY-MM-DD --reason TEXT` | that the exchange cancelled a session (below) | no |
| `python3 -m marketdata verify --out DIR --first YYYY-MM-DD --asof YYYY-MM-DD` (give `--asof` the last recorded session, since its default, today, reports today's unrecorded session as missing) | Checks whole-market recordings and gaps, reports the first failure of each independent check per file and exits 1 on failure. A span with no NYSE session is refused. See [Checking recordings before an upgrade](#checking-recordings-before-an-upgrade). | no, and it never uses the network |

`backfill` reads the retractions in `--out DIR`. It skips each cancelled day
without requesting bars or counting it toward `--sessions`, reaching further
back for the requested number of sessions. A retracted day whose grouped or
universe bars are already recorded contradicts its retraction: `backfill`
stops before any request, exits 1 and leaves both files for you to settle.

`--sessions` must be positive. For `bars` and `actions`, `--lookback-days`
must be zero or more. Zero selects just the end date. The command rejects
invalid counts with exit 2 before looking up the key or making a request.

If your recordings hold an older 253-session backfill, extend it to 260
before a fresh run's first decision: `backfill --sessions 260` resumes and
records only the missing days. A stock you hold with a missing day is scored
across it when it has at least 253 usable closes within the last 260
sessions; with fewer (for example, a 253-session backfill with one missing
day leaves 252), it reads `short-history` and is sold. 260 sessions leave
the seven spare days the rule allows.

`--asof` defaults to today's date in New York, not the computer's own time
zone. The session is the latest NYSE trading day on or before it, taken from
the committed NYSE calendar (`nyse_calendar.py`).

The key comes from `MASSIVE_API_KEY` in the environment, else
`--secrets-file` (on the server: mode 600, outside the repository), else the
Mac Keychain item `MASSIVE_API_KEY`. It is sent only as a request header and
only to `https://api.massive.com`. It is never printed, logged or written.

The secrets file may be laid out one of two ways. It may hold the key alone,
on one line. Or it may hold `NAME=VALUE` lines, like the server's
`secrets.env`: then only the one `MASSIVE_API_KEY=` line is read, and every
other entry is ignored. Blank lines and `#` comment lines are ignored in both
layouts, spaces and tabs around a line and Windows line endings are dropped,
and so is a UTF-8 byte-order mark. A carriage return that ends the last line
of the file, with no newline after it, is dropped the same way and the key is
accepted: it is the whole key, so nothing is cut short. Only a newline ends a
line: a form feed, a Unicode line or paragraph separator or a no-break space
inside the key is not a line end or padding, so the key is refused, never cut
short. Anything else is refused, and nothing is fetched: a file that is not
UTF-8 text; a file with any line, a comment line included, that holds a line
break other than the newline (a carriage return not just before it, a form
feed, a Unicode line or paragraph separator and the like), since such a break
could hide the key line inside a comment; a file of more than one line with no
`=` in it; a `NAME=VALUE` file with a line whose part before the first `=` is
not a variable name (letters, digits and `_`, not starting with a digit: a
value wrapped onto a second line, say, or `=value` or `two words=1`), or with
no `MASSIVE_API_KEY=` line, an empty one, or two of them, or whose line right
after the `MASSIVE_API_KEY=` line is an entry with an empty value or one made
only of `=` (the shape of a key's tail wrapped onto a second line, such as
`abcd==`; put a blank line or a comment between the key and an entry left
empty); or a key that is not one run of printable ASCII characters with no
space, quote or `#` (or is the bare name `MASSIVE_API_KEY`). A key that itself
contains `=` must be given in the `MASSIVE_API_KEY=` form, which keeps
everything after the first `=`. The refusal names the file but never shows
anything in it. A file with nothing but blank and comment lines counts as no
key, so the Keychain is tried next. (The daily data job, `ti-data`, always
reads the `MASSIVE_API_KEY=` line; see "The daily data job".)

## Recording

Each answer becomes `DIR/<kind>_<session>.json` (splits and dividends also
carry the start of their window in the name). The file holds the raw rows as
Massive sent them, the source, the time they were fetched and a SHA-256
fingerprint of the content. The job never overwrites a file. It refuses a
repeat request, and a backfill verifies an existing recording before
skipping it.

For `marketdata bars`, give `--instruments` a comma-separated list of plain
tickers. Each entry must match `PLAIN_TICKER` (`[A-Z][A-Z0-9.-]{0,9}`) in
full. Start with an uppercase ASCII letter and follow it with up to nine
uppercase ASCII letters, digits, dots or hyphens. Spaces and empty entries
are invalid. The command checks the whole list before looking up the session
or making any request. For example, `AAA,,BBB` fails with
`configured instrument 1 must be a plain ticker` and writes nothing.
Whole-market recordings keep the original symbols. See [Encoding](#encoding)
for how diagnostics display them.

**When a file is installed.** The job checks each temporary recording before
it can acquire its final name. The entire file must fit in 256 MiB and nest
at most 64 objects and arrays deep, counting the outer document and the
`record` object. JSON escapes, spaces and the digest can put a recording
over the byte limit even when the downloaded pages fit. Sector refusals
and owner decisions have a tighter limit of 1 MiB per file. Grouped bars,
splits, dividends and Nasdaq screener rows also pass the streaming checks
below before installation. If a limit stops a write, `new record for <path>
not installed` identifies the rejected temporary file. Any recording already
at that path is unchanged. Keep it and report the file name and limit to
the orchestrator.

The job writes and syncs a temporary file,
then installs it under its final name with a hard link (ADR 0018). The
same rule applies to streams. A failure before the link leaves the final
name unchanged. Earlier files from the same run stay in place.
After the link the whole file is visible. For a recording, the job syncs
the file's directory, then the parent of each directory it created to
reach it, innermost first. The standalone `marketdata encode` command
syncs only the stream's existing destination directory.

Every time `ti-data` installs or reuses a stream, it syncs the run folder,
then the instance folder (`boost` or the Momentum instance), then the
streams root and finally the root's parent (ADR 0018). This includes
folders left by a refused or interrupted firing, even if Momentum wrote
only the lock file and an empty manifest.
Momentum also syncs its folders before the stream exists. Every firing,
before it takes its lock, syncs the streams root and then the root's
parent, the folders that hold the instance folder and the streams root
(either may have just been made). If one of those syncs fails, the
firing exits 1. The folders may stay, but nothing is written in them,
and the next firing syncs them again before it writes anything. When it
writes a run's first, empty manifest, it then syncs the instance folder
too, whether the run folder is new or was left by an interrupted firing.
If that sync fails, the firing exits 1 and the empty manifest stays; the
next firing uses it and syncs the instance folder again once the stream
is installed.
The folder holding the streams root must already exist. The job
creates at most the streams root itself, so the last folder it syncs
already holds every name it creates. Otherwise it refuses and exits 1
before making any folder: create that folder, then run it again.

If any of these directory syncs fails, the command reports `NotDurable`
and exits 1. The file is already installed but its name may not survive
a power cut. Check that it reads, keep it in place and resolve the disk
fault. A second write to that name will be refused. A Momentum stream left
this way is not in the run's manifest yet; the next firing takes it in and
lists it before it links another stream ("A job for the IRAs", step 4).

If all syncs succeed but the temporary file (`<random>.part` in the same
folder) cannot be removed, the command reports `NotCleanedUp` and exits 1.
The message names the installed file first and the temporary file after it.
The installed recording or stream is durable by then. Keep it in place
and do not record or re-fetch it again. Fix the fault (a full disk or
wrong permissions, say), then delete the named `.part` file by hand.
The next run reuses the installed file.
If both a directory sync and cleanup fail, the job reports `NotDurable`.

After a power cut, check that the stream and its run folder are still
there. If either is gone, write nothing and stop: stop every data timer
(`ti-data.timer` and each `ti-data@*.timer`), do not run `provision.sh` or
restart the server (either one starts the timers again) while it waits,
and alert the owner. Do not restore the server snapshot for it, since that
rolls back both accounts.

If the whole run folder is gone, a firing that runs anyway writes nothing
and refuses. A timer firing cannot start a run's stream over, because only
the warm-up (`--backfill-from`) does. If the engine's log holds no committed
delivered input (market data, or the adapter's snapshots and marks), the
message says the run has no stream yet and tells you to run the warm-up.
If it holds any, the message says to bring it to the owner, who puts an
earlier run's log back. Do not run the warm-up, and do not put any log back
yourself: the message does not know the folder was lost, so leave it for
the owner.

Massive request logs and errors use fixed endpoint names such as
`grouped bars` and `tickers`. The error for a failed request or page of one
instrument's bars or dividends, one session's ticker listing, or a
recorded session's grouped bars also starts with the configured ticker
and view, such as
`SPY raw daily bars: `, or the session, such as
`tickers for 2026-11-27: `, and `grouped bars for 2026-11-27: ` when
the backfill or the daily job records a session's grouped bars.
A retry reports HTTP 429 and the wait.
Request paths, query strings and the vendor's HTTP error text stay out
of these messages.

Before recording a Massive answer, the job checks every page, including
the last. Each must be a JSON object with no duplicate fields, an explicit
`status` of `OK` or `DELAYED`, and a `results` list of objects except for
empty bar responses. Bar pages require `resultsCount`. Reference pages
(tickers, splits and dividends) can omit the count. Any `count` or
`resultsCount` must be an integer equal to the number of rows on that page.
If present, `queryCount` must be an integer at least as large as the row
count and zero for an empty page.

An empty page requires `OK`, zero for every supplied count and no
continuation. Only grouped and daily bars may omit `results`, and only
when `resultsCount` is zero. A trading session still needs bars and a
universe still needs tickers. For splits and dividends,
`{"status":"OK","results":[]}` covers the window. Omitting `results`
leaves it uncovered even if the count is zero.

Whole-market bars come in one page. For other requests a `next_url` must
lead back to the same Massive endpoint over HTTPS with one nonblank cursor
that has not appeared before. The URL parser keeps recent URLs in a cache.
A `next_url` longer than 8,192 characters is refused before the parser sees
it, so a run of long cursors cannot build up there. Only the last page
omits `next_url`. Both the downloader and the row reader track each cursor
by its 32-byte SHA-256 digest and refuse the whole answer if page 300
still points to another page.
The downloader also refuses the answer before asking for another page once
the pages it has downloaded add up to more than 256 MiB ("exceeded
268435456 bytes"). That bounds one answer's downloads. The whole market's
splits and dividends are not kept in memory as they arrive: each page's rows
are written to a temporary file and the recording is written from it
("Memory the data job needs", below). For the other paged requests (one
instrument's bars and dividends, the listings) the pages are kept in memory
once read, and those are a few times larger, so their bound is on the order
of a gigabyte, not 256 MiB.
It checks ticker symbols and types on listings and the requested adjustment
on each instrument's daily bars.

For whole-market splits and dividends, the job checks both responses
before writing either new file. Each row must be a JSON object. A retry
keeps any file already recorded for that window. When reading those files,
`history.load_actions` checks IDs and tickers for every action in scope.
It checks dates and numeric amounts or split ratios for required and
optional instruments, including holdings. For stocks that appear only in
the universe, the encoder excludes affected sessions as described under
[Encoding](#encoding). Without a ticker filter, the reader checks every row.

A bad row for a ticker outside that scope stays in the recording and is
ignored unless it shares an ID with a requested action. A missing or
unusable ticker stops the read because the job cannot tell whether the
action affects the account.

For whole-market bars, the job requires Massive's `adjusted` flag to be
`false` and saves that value. Every bar's `t` (milliseconds since the Unix
epoch) must fall on the requested date in New York, including bars the
strategy will never use. The job repeats both checks when it reads a
`grouped` or `universe` recording and checks that the kind and session
inside match the file name. If both files exist, each must pass and their
bars must agree.

A backfill, `marketdata universe` and a re-fetch all refuse a whole-market
answer with a missing, blank or repeated ticker before recording that answer.
The check for repeats starts over each session. The IRA's job copies a
`grouped_` file's bars into a universe only if its tickers and fetch time
also pass the [encoder's checks](#checking-recordings-before-an-upgrade).

A failed bar check stops publication. Recordings already made stay in place.
Neither job replaces a bad recording. **Before moving a grouped file**, check
for later `grouped_` or `universe_` recordings. If there is one, leave the
file in place and stop for a person, and do the same if you cannot tell
(a recording whose name gives no valid date). Only `--refetch` makes that
check: ordinary backfill would fetch a moved file again at its next firing,
so stop every data timer (`ti-data.timer` and each `ti-data@*.timer`)
before moving it. Follow
[Re-fetching one grouped file](#re-fetching-one-grouped-file). Leave a bad
`universe_` file in place for investigation.

Older recordings carry a locally set `adjusted`
flag, so replay cannot prove what Massive originally reported. Check the
server's recordings before installing a build with these checks
("Checking recordings before an upgrade", below).

## Adjusting

Massive's whole-market bars are raw: a 2-for-1 split halves the price
overnight and a dividend drops it by the cash paid. A strategy reading raw
prices would see those as losses. Two adjusted views fix that, both computed
from the recorded raw bars and the recorded splits and dividends, never from
a vendor's own adjusted series:

- **Split-adjusted**: prices and volumes restated as if every split had
  already happened (or had not yet).
- **Split- and dividend-adjusted**: also corrected for cash paid out, so a
  dividend is not a false drop. Boost's RSI(2) and momentum's scores,
  volatility and trend read this view. Orders are still priced from the raw
  close. The daily summary and the dashboard also read SPY's in this view,
  for the SPY side of the equity comparison only: its day-to-day ratios are
  SPY held with its dividends reinvested (alerts and dashboard chapter, "How
  the comparison with SPY works"). Your own account's figures never come
  from it.

The rule (stated in `adjust.py`) is the one QuantConnect uses: a split
multiplies by its ratio, and the cash dividends sharing one ex-date are one
correction, (P minus their total cash) / P, where P is the raw close of the
session before the ex-date. An ordinary and a special dividend paid on one
date are therefore added together, not applied one after the other.

There are two forms of the same rule:

- The backward form works from the last recorded session, as QuantConnect
  does. It lives only in the tests (`adapter/marketdata/tests/backward_adjust.py`),
  as an independent check of the forward form.
- `adjust.forward_factors` works forward from a fixed **base** session. On
  the base the adjusted price equals the raw price; each later split or
  dividend scales the later bars. A bar's adjusted figures depend only on
  events up to its own session, so a bar already handed to an engine is
  never restated by a later dividend. The encoder uses this form.

Both forms give the same day-to-day returns; their price levels differ by a
constant per stock, so momentum and volatility agree.

Splits and dividends are read through one reader, `history.load_actions`.
Recorded windows overlap, so an action that appears in several is counted
once (by Massive's id). The recorded windows must together cover every day
asked for.

## Encoding

`encode` reads only the recordings and writes a new file (never overwriting
one) of envelopes, one per line. As with a [recording](#recording), a
failure before the hard link leaves the final name unchanged.
A directory sync failure after the link leaves the complete
stream in place. For momentum (the default, `--engine momentum`) the order is:

1. one `market.session.calendar`: every session from the first to one past
   the last, from the NYSE calendar;
2. for each session, oldest first:
   - a `market.bar.completed` version 2 for each instrument asked for that
     traded that session: the raw view, the split-adjusted view and the
     split- and dividend-adjusted view, with the base it was adjusted from;
   - a `market.universe.snapshot` where a universe was recorded: one row per
     common stock with a bar that session, with its raw close and volume and
     its sector label and the label's source;
   - a `market.session.closed` naming exactly the bars written.

Each row in a universe recording's `tickers` list must be an object with
nonblank text in both `ticker` and `type`. If the list repeats a ticker with
the same type, `encode` counts it once. It refuses the whole stream for a
malformed row or conflicting types. Both `verify` and `encode` identify the
zero-based row, the invalid field and what it must contain. For a conflict
they give both row indexes.

Exclusions, bar and adjustment errors, and universe diagnostics display
`[nonstandard ticker]` for symbols outside the [plain ticker syntax](#recording).
Whole-market processing still uses the original symbol. Several stocks can
share that label. To identify one, match the session and reported field or
row index to `bars[].T` in `grouped_<date>.json` or `universe_<date>.json`,
or to `tickers[].ticker` in the universe file. For an adjustment, check the
action recording for the reported date. Leave the recordings unchanged.

Boost reads only its one instrument's bars and the session closes, and
refuses any other input, so `--engine boost` writes just those: no calendar
and no universe snapshot, even where a universe was recorded. It needs
exactly one `--instruments` entry (for example `SPY`) and no `--optional` or
`--universe-members`. The account snapshots and the mark Boost also reads are
the IBKR adapter's, made from one account reading as it delivers the file;
the mark's price is this step's bar close ("What happens to the file",
below).

Every bar's time is the session's close: 4 p.m. New York, or 1 p.m. on an
early close (the day after Thanksgiving, and July 3 and December 24 when they
trade). Running `encode` twice over the same recordings writes the same bytes.

Keep `--base` the same for the life of an engine's journal. The engines refuse
an instrument's bar on a different base from its earlier bars, so changing the
base needs a new run.

`--instruments` names instruments that must have a bar every session;
`--optional` names ones written only where they traded. `--universe-members`
also writes a bar for every common stock in the universe, about 5,000 a
session. That stream is correct, but large: a year of warm-up is about 1.3
million envelopes. The compact stream below is the shape the owner chose
(2026-10-16) and the one to run the IRAs on.

The momentum configuration must declare which shape its stream is, in
`momentum.universe_input`: `"bars"` for a stream written with
`--universe-members`, `"compact"` for one written with `--ranker`. The
engine refuses a configuration without it and never infers the shape from
the inputs. `encode` with neither `--ranker` nor `--universe-members`
writes a bars stream with bars only for the instruments named with
`--instruments` and `--optional`, so most of the 500 ranked stocks have no
bar: a momentum engine configured `"bars"` withholds each month's decision
from it as `missing-bars` (every ranked stock needs its bar, even when the
stocks you hold rank), and one configured `"compact"` as
`histories-missing`, so it is not a stream to run an IRA on ([the momentum
universe](momentum-universe.md)).

### The compact stream (`--ranker`)

With `--ranker`, `encode` writes the compact universe input:

- bars only for the instruments you name (`--instruments`, `--optional`):
  SPY, IEF, SHY and anything you hold;
- the one universe snapshot per session, as above: every common stock's raw
  close and volume and its sector label;
- at the last session of each month (a decision session), right after that
  snapshot, one `market.close.history` for each of the 500 stocks the engine
  will rank, carrying that stock's split- and dividend-adjusted closes for
  the last 260 sessions (the engine keeps 260 so a stock you hold can be
  scored across a missing day; [the momentum universe](momentum-universe.md)).
  They are exactly the closes its daily bars would
  have carried, and a session a stock is left out of for bad data (see
  below) is missing from its history, just as its bar would be.

So a month costs about 21 small sets of bars, 21 universe snapshots and 500
histories, instead of about 105,000 bars. A new journal's warm-up is only the
named instruments' bars (SPY's 200-session trend among them; start `--first`
at the base for that), not every stock's: the first month's histories carry
the stocks' 260 sessions.

Which 500 is the ranking rule, and that lives in Go, so this step never
works it out itself. `--ranker` names the command that does:

```
python3 -m marketdata encode ... --ranker "bin/universe-rank -config momentum.json"
```

`universe-rank` refuses stray positional arguments and names the first one
before reading the configuration or any snapshots.

`universe-rank` (`go build -o bin/universe-rank ./cmd/universe-rank`) reads
the IRA's own configuration file, which must say `"universe_input":
"compact"` (it refuses `"bars"`), and answers, for each universe snapshot,
whether its session is a decision session, which stocks the engine will rank
from it, and how many sessions of closes each history must cover. It uses
the engine's own code for all three. `encode` starts it once per universe
session, with that one session's snapshot (about 500 starts for a two-year
warm-up, a few seconds in all; one start for a daily firing), and stops one
that has not answered within 60 seconds. The engine then ranks the snapshot again
itself and refuses the stream if the histories name any other set of stocks,
so a mistaken or stale ranker cannot slip a different universe in.

In the compact stream the calendar starts at `--base` rather than `--first`,
because the histories reach back to the base and the engine refuses a close
on a day its calendar does not list. A decision session with no universe
recording gets no histories, and the engine withholds that month's decision
(`missing-universe`) and alerts, rather than decide from part of the market.

**Memory the compact stream needs.** The IRA's rule ranks the whole market
every session, so unlike Boost this step cannot simply ignore the other
stocks. It never needs all of them at once, though: it lists the recordings
once, then reads them one session at a time, three times over. The first
read checks every recording and notes, per stock, only the few figures that
decide which sessions a stock is left out of for bad data (its bad days, its
first close, and its close on the session before each of its dividends). The
second builds each session's snapshot and asks the ranker about that one
session. The third writes the stream as it goes, never holding the whole
file, and keeps only the closes of the stocks ranked at a decision whose
260-session window covers that day, 8 bytes a close, dropping them once the
last decision that needs them is written. The stream is byte for byte the
one the step wrote before it read this way (a recorded fixture in the tests
pins it).

Every read uses the listing taken at the start, bar and sector recordings
alike, and each file is opened and checked against the listing before it is
read. A bar recording of a session inside the encode's span that arrives
after the listing (the daily universe step finishing late, say, when
`--asof` is that day) refuses the stream as missing ("no recording for
trading day ..."); encode again once it is recorded. A bar recording outside
the span, or a second one beside a recording the day already has, is
ignored. A sector recording that arrives after the listing is ignored for
this run: the newest listed one within 7 days is used, or, if there is none,
the stream is refused ("no sectors-... recording on or before ..."). A
listed recording replaced or removed before one of its reads refuses the
stream ("... changed during the encode" or "... disappeared during the
encode"); run the encode again. One replaced while it is open being read is
read in its original form, the one listed.

The budget is **64 MiB of Python memory** (the tracemalloc peak, the measure
the Boost figures above use), for the warm-up and the daily firing alike,
and it holds at the real market's size. The test's made-up recordings hold
2,000 listed stocks in each session, with quarterly dividends, some splits
and 500 stocks ranked; `make check` runs them over two years (502 sessions,
2025-01-02 to 2026-12-31) and a plain `make adapter-test` over fourteen
months (291 sessions) in about half the time. Over two years the warm-up
peaks at about 13 MB and the daily firing at about 13 MB, where reading
every session at once peaked at about 2.3 GB and 1.15 GB; the test also
holds the two-year fixture under 19 MiB, the 64 MiB budget scaled by the
fixture's share of the real-size peak (13.2 MB of 43.2 MB), so a regression
that grows the peak in proportion past 64 MiB at the real size (about 1.5x)
fails on the fixture first. Measured once on made-up sessions
of 10,000 instruments over the same two years, the warm-up and the daily
firing each peak at about 43 MB of Python memory, and about 90 MB and 96 MB
for the whole process: both the test's ~13 MB and the real size's ~43 MB
are under the one budget, and far inside
the 4 GB server beside the Gateway, three engines and their adapters; the
whole server's total is measured on the server before the IRAs go live.
With 150,000 synthetic rows of the market's dividends recorded besides,
the daily firing at the real market's size peaks at about 93 MB
whole-process, the same as without them, because the action recordings are
read a row at a time, so their size no longer moves the peak (the server's
two-year recording is 96 MB: the Boost job's "Memory the data job needs",
below).

What moves the peak, at the sizes measured:

- one session is held, so about 4 MB per extra 1,000 stocks listed in a
  session;
- the ranked stocks' windows, 8 bytes a close: about 1 MB for 500 stocks
  x 260 sessions. A stock ranked at any decision whose window has started keeps its closes,
  so a year in which the ranked set changes completely every month holds
  about thirteen months' sets at once, 8 bytes a close: about 13 MB for
  6,500 stocks, still inside the budget;
- the length of the history, through what is kept for every session: the
  named instruments' bars (SPY, IEF, SHY and the holdings, a few per
  session) and their adjustment figures, a date and a few figures per
  session for the ranking (which sessions decide, and when each universe
  was fetched), and the span's split and dividend rows of the instruments
  the stream reads (the named ones and the universe members; the market's
  other actions, funds' distributions among them, are read a row at a time
  and not kept). Fourteen months peak at about 11 MB, two years at about 13;
- bad data: each stock keeps the reason for its first 3 malformed bars and
  counts the rest as runs of sessions with one shared reason, so a feed
  broken for many stocks every session adds a few entries per stock, not
  one per stock per session (the exclusion lines then name the first 3 bad
  bars and the runs after them). A stock that alternates between good and
  bad bars day by day costs one entry per bad stretch.


### A session the exchange cancels

Now and then the exchange closes on a day its normal rules call a session (a
national day of mourning, a storm). Left alone, that day looks like a gap in
every stock's prices, and the momentum rule refuses to rank a stock with a
gap in its last 253 sessions: the IRAs would stop rebalancing for a year.
Record the closure once:

```
python3 -m marketdata retract --out DIR --session 2026-11-25 --reason "NYSE closed: national day of mourning"
```

From then on `encode` writes the calendar from the NYSE rules as before,
followed at once by a `market.session.retracted` for that day, and treats the
day as no session: it needs no price recording, histories skip it, and the
calendar reaches one extra session ahead to step past it. The engine removes
the day from its calendar, so every window simply reaches one session
further back. If the cancelled day was the last of its month, the session
before it becomes the decision session. If that session has already closed
when the retraction arrives, an engine configured `"bars"` decides at
once; one configured `"compact"` waits for that session's histories, which
a stream encoded from the next session on does not carry, and withholds the
decision as `histories-missing` if the next session closes first (see
[momentum-universe](momentum-universe.md)).

**Boost.** The same recording serves Boost. Its stream carries no calendar,
so nothing is written for the cancelled day, not even the retraction: the
day is simply not there, and Boost's next decision follows the session before
it ([boost](boost.md#a-day-the-exchange-cancels)). A firing for the cancelled
day itself returns the last real session's file unchanged, and the next
session's file follows on from that one. A split or dividend dated on the
cancelled day counts from the next session.

Before stepping back from a cancelled session, both jobs check for its
`grouped_` and `universe_` files. If either file exists or the job cannot
tell whether it exists, the firing stops for a person. It publishes nothing,
even if Massive would report no trading. Stop every data timer and keep the
recordings unchanged for the owner.

**Both jobs check the day with Massive.** Neither engine could notice a
retraction of a day that really traded, and the IRA's file is never rewritten.
So each firing that steps over a cancelled day, Boost's or the Traditional
IRA's, first asks Massive for that day's bars, one request a day. It asks only
about the cancelled days after the run's last file; a warm-up has no file yet,
so it asks about every one in its history.

- Massive returns `{"status":"OK","resultsCount":0}` or the same answer
  with an empty `results` list. Any other counts must also be zero and
  there must be no continuation. The day is confirmed and skipped,
  and the job prints `ti-data: <day> is recorded as cancelled and Massive has
  no bars for it: stepped over`. Nothing is recorded for the day, and it is
  not asked for again once a later session's file is written.
- Massive has bars: refused, "<day> is retracted, but Massive has bars for
  it". The retraction is probably wrong (a mistyped date). Check, then move a
  wrong one to `/var/lib/trend-investing/data/quarantine/` and start the job
  again.
- Anything else (an error, or an answer that "does not confirm" the day) is
  no confirmation. The job publishes no new stream. A 403 for the latest day
  waits for the next firing until 08:00, then fails and pages, as for any
  session. Until a firing confirms the day, that account gets no new file
  and its engine decides nothing new.
  Leave the retraction in place if you know the exchange closed, and go by the
  job's message:
  - For "does not confirm that the day had no trading", read the reason
    in parentheses. For a request or HTTP error, check the network, Massive,
    the plan and the key, then start the job again.
  - For an unusable response, invalid results or a count error, retry once.
    If it repeats, keep the message and ask the orchestrator to check
    Massive's answer for that day. No setting overrides the check.

Check the date before you record a closure: a wrong one stops both jobs, and
both accounts get no new file until it is moved away.

Until the closure is recorded, the day is a missing session and Boost's job
refuses every firing that reaches it ("no bars for trading day ..."): the NYSE
rules are what tells the job a session is missing, and only a recorded
retraction excuses one. On the server, record it in the job's own data folder,
before the next morning's firing if you can. The installed `ti-data` file holds
the command; run it as the job's own user, since only the user who wrote the
record can read it:

```
sudo -u ti-trader env PYTHONPATH=/opt/trend-investing/bin/ti-data \
  python3 -m marketdata retract --out /var/lib/trend-investing/data \
  --session 2026-11-25 --reason "NYSE closed: national day of mourning"
```

Record only a day that never traded. `marketdata retract` can record a
closure even when bars exist. The jobs refuse the conflict when they reach
it. Never use a retraction to get past a bad bar recording. If a stream
already holds the day as traded, leave it unchanged and stop for a person.
The engine may have read it ("A file already written differs", below). A
cancelled `warm_up_start` is refused too: a run needs a real first close.

A stock written only because it is a universe member is left out of some
sessions, instead of refusing the stream, when its data is bad. No bar is
written for those sessions and the session close does not name it.

- A malformed bar (a missing or negative close or volume, a number too large
  for a finite float, a high below the close) leaves out that one session's
  bar and its universe snapshot row. A momentum engine
  configured `"bars"` needs a bar for every stock it ranks from the
  snapshot, and the stock is not ranked from that session's. Nothing more
  is needed: the momentum rule ranks a stock on its last 253 closes
  and leaves it out of any month's ranking whose window is missing a
  session, and records why (ADR 0026, point 5). So the stock is ranked
  again when its window is complete under that rule, 253 sessions after the
  bad one.
- A split or dividend that cannot be adjusted exactly is not applied, so
  the stock's adjusted prices jump at the ex-date. Only the first session on
  or after the ex-date is left out, as for a malformed bar, and the prices
  on each side of the jump have their true returns. No complete 253-close
  window spans the jump, because the ex-date session is missing from every
  such window, so the momentum rule ranks the stock again once its window
  lies wholly after the jump, 253 sessions after the ex-date. If that
  session also holds a malformed bar, it is still one session left out and
  both reasons are named. Two Go tests pin the rule this relies on: a stock
  with more than 253 closes but one session missing inside its window is
  left out of the ranking, not ranked on a shifted window
  (`TestScoreLeavesOutANameWithAGapInItsWindow` and
  `TestDecideRecordsEveryRankedName`, in `internal/targetweight/momentum`).
- A split or dividend with no readable date cannot be placed, so that stock
  is left out of every session.

Each session a stock is left out of, its universe snapshot row is left out
too, whichever stream is written (`--universe-members`, `--ranker` or
neither), so every stream ranks the same stocks. Its bars before the bad
session are written as usual, so bad data later on never changes an
earlier session. `encode` names each stretch on stderr (`marketdata: excluded
TICKER from FIRST to LAST (N sessions): reason`). SPY, IEF, SHY and every
other instrument are still written, and the same bad data in SPY, IEF, SHY
or any instrument named with `--instruments` or `--optional` still refuses
the whole stream. That refusal is what lets the engine score a stock you hold
across a missing day (ADR 0026 point 5, amended 2026-10-18): a holding named
with `--optional` can be missing a day only because it did not trade, never
because a split was left unadjusted. That guarantee holds only for the
compact stream (`--ranker`, below), where only named stocks have bars.
Naming every stock you hold with `--optional` is mandatory: one you leave
unnamed is treated as not held when its prices have a gap. In a bars stream (`--universe-members`) every member
has bars, named or not, so the engine scores no holding across a gap there
at all: a held stock with a gap is sold, as before 2026-10-18.

Sector labels are GICS from iShares' IWV holdings where it lists the stock,
else Nasdaq's sector, both mapped onto Morningstar's eleven sector names so
the momentum cap counts one vocabulary (plan.md section 4). A stock neither
source labels gets no label, and the momentum rule ranks it with no sector
cap, as the backtest did ([momentum-universe](momentum-universe.md)).
`encode` refuses a session whose iShares file has no `Sector` column, whose
screener response has no `sector` field, or in which either
source's stocks map to no Morningstar sector at all: a renamed column or vocabulary is an
outage to fix, not a month of unlabelled stocks.

If a downloaded source has unambiguous rows but none of their sectors
maps, the IRA job and `marketdata sectors` save the first refusal for
session D in `sector-refusal_<D>.json` in the shared recordings folder.
They exit 1 without installing either new label file. A source already
recorded stays unchanged. A later refusal for D keeps the first record.
Look in the later firing's message for the source and reason that time.
Both IRA jobs check the shared refusals before publication, even when
the requested session predates D. See [A job for the IRAs](#a-job-for-the-iras).

The refusal names the source, the URL read, the download completion time
in UTC and the reason. It holds the SHA-256 of the decoded text encoded
as UTF-8 and the count of distinct sector names in unambiguous rows.
For inspection it keeps the first 100 names after cutting each to 100
characters and sorting by Unicode code point. The recording's own digest
covers all those fields. Ordinary parse errors, late downloads and
unavailable sources leave no such record.

**Never point standalone `marketdata encode --stream` into a run folder.**
It does not check refusal records. The adapter can pick up a file by
name even if no manifest lists it.

An iShares equity row whose `Ticker` has no letter or digit (iShares writes
`-` for some holdings) labels no stock and is skipped, so its sector cannot
pass the vocabulary check for the stocks that do have tickers.

At download, verification and replay, every Nasdaq row must have a
nonblank text `symbol` with at least one letter or digit (a symbol of
punctuation only would label no stock). At least one row must have a `sector` field.
An individual row can omit it or supply `null` or empty text for no label.
Any other value must be text. A bad row stops the download before either
new file is installed. So does a screener download that repeats a JSON
field anywhere, even if its last value would pass. Verification and replay also reject duplicate JSON
fields anywhere in the IWV file, including the outer document and its
`record` object, even if the last values match the digest.

The iShares file is read from the address the fund page's own Download link
gives (`.../ishares-russell-3000-etf/latest-holdings.csv`). The older
`.ajax?fileType=csv` address began answering with the fund's web page instead
of the file on 2026-11-11. The job refused that page ("no 'Ticker,' header:
not an iShares holdings file"), so the session of 2026-11-11 has no
universe. If the warning
returns, open the fund page in a browser, check where its Download link now
points, and change the address in `adapter/marketdata/sectors.py`; the job
never signs in or accepts a site's terms to reach a file.

Both sources serve only today's file, so `sectors` records the latest
settled session only: from an hour after its close until the next session's
close. `--asof` on a weekend or holiday means the trading day before it. A
fetch for a past session is refused before it starts, because today's file
saved under an earlier date would let a backtest use labels it could not
have had. Each recording's fetch time is the moment its download finished;
if any download finishes at or after the next session's close, `sectors`
records nothing and refuses the session the same way ("... is no longer the
latest session"), also when that download fails at or after the next close
(a body that cannot be decoded, or a redirect followed at the deadline). A rerun checks existing recordings and fetches only missing
sources. If both recordings pass, the check succeeds even after the window closes.
When it asks both and one fails, it installs neither label file, so the
next attempt asks both again. A vocabulary refusal still leaves its own
record as described above.

For both sources, verification and replay require the recorded URL to use
HTTPS on `www.ishares.com` or `api.nasdaq.com`, as for the final download
after redirects. The fetch time must be inside the session's window and
match the writer's whole-second UTC format exactly, for example
`2026-03-27T22:00:00Z`.

#### A recorded retraction with a bad fetch time

Both jobs refuse every firing while a `retraction_<date>.json` with a bad
fetch time is in the data folder, so neither account gets a new file.

If the file was good once and has been damaged since, only a separate,
unchanged copy of that good file can restore it. Keep the damaged file
as evidence. Never restore the whole server for this. The daily Lightsail
snapshot, the only automatic backup, rolls back both accounts' durable
state ([server](server.md#backups)).

Without that copy, **stop for a person**. Both jobs keep refusing on their own,
holding up both paper runs. Leave both jobs and every file as they are.
Keep the message and ask the orchestrator. Do not move the retraction or
record the closure again. If `retraction_<date>.json` exists,
`marketdata retract` reports `marketdata failed: AlreadyRecorded: <path>`.
With the name free it writes the current time. It neither checks published
files nor prevents a job publishing while the recording is missing.

**If someone already moved or replaced it**, stop every data timer
(`ti-data.timer` and each `ti-data@*.timer`) and let running jobs finish. Allow no starts by hand or
warm-ups for the old runs. Then stop for a person, who stops delivery
before any further change or restart.

**What to check with the owner.** Check every run folder under
`/var/lib/trend-investing/data/streams/trad-ira/` and likewise for any
other IRA sharing the recordings. Use the session inside the retraction.
After a crash resume the folder keeps the **first** `TI_RUN` in the chain.
Compare each run's `manifest.json` with its stream files. Count the day
as covered from the run's `base` through any file's `last`, inclusive,
even when the file starts later. Also count it as covered if a manifest
is missing or unreadable, a stream is unlisted or coverage is in doubt.

- **Without the retraction or bars**, a job yet to reach the day asks for
  bars when it gets there. A clean empty answer gives
  `no bars for trading day <date>`. A job whose files already cover the
  day does not backfill it. Reading that history can give
  `no recording for trading day <date>`. If the missing retraction
  explained a gap between IRA files, the job can first report
  `the run's files are not one unbroken chain`.
- **With a new recording**, the fetch time goes into `recorded_at`.
  Changing it changes the bytes of every IRA file carrying the closure.
  The IRA re-encodes the requested file, files reached by changed split
  or dividend recordings,
  and an unlisted newest file during recovery. A changed retraction alone
  triggers no full check. `--reencode-all` only lifts the 15-file limit
  on the split and dividend checks. `--rebuild-manifest` checks every file
  during a rebuild and refuses a readable manifest. Neither flag makes
  the job read-only.
- **Which message comes first.** The job checks affected old files before
  checking a new file as the adapter would. Whether the reason changed or
  stayed the same, an old file can give
  `differs from the stream its recordings and the engine log <log> give now`.
  Only if the new file reaches the adapter check can a changed reason give
  `it names input marketdata:retracted:<date>, which <file> names too`.
  For a repeated retraction of the same version, that check compares the
  source, session and reason. A change of time alone passes it.

A run whose published history differs needs an owner-approved
[fresh run](../runbooks/durable-log.md#start-a-fresh-run-after-an-earlier-one)
and its own warm-up before delivery and the timer resume.

## The daily data job

On the server, one job does all of the above for the Boost engine every
weekday, with no one at the keyboard (each IRA has its own instance of it:
"A job for the IRAs", below): `ti-data` (`adapter/marketdata/tidata.py`,
installed as `/opt/trend-investing/bin/ti-data` and run by `ti-data.service`).

**When it runs.** At 06:05, 07:05 and 08:05 New York time, Monday to
Friday (`ti-data.timer`), each time for the previous session: Tuesday to
Friday read the day before, Monday reads Friday, and the morning after a
holiday reads the last session before it. The market closes at 4 p.m. (1 p.m.
on an early close), and a session is not recorded until an hour after its
close, so its prices are final; a test checks every firing of the timer
against the service's `--settle-minutes 60` for every weekday of 2026 and
2027. Once the day's file exists, the later firings find it and fetch
nothing. If the server was off, the run happens when it starts again, and
catches up every session it missed in one file. A run that hangs is stopped
after an hour (`TimeoutStartSec=1h`) and shows as failed, like any other
refusal.

**The free plan's timing.** On Massive's free plan a session's prices are
not served on the evening of the session: asked at 17:05, 18:05 or 20:05 on
the day, Massive answers "403 forbidden", and the same request succeeds the
next morning (confirmed on the real server: a run at about 7 a.m. on
2026-10-27 recorded the session). The adapter's account reading is then
taken the next morning, and it stands for the session's close only with the
Flex reader's executions proof (your decision of 2026-10-27): IBKR's Trade
Confirmation statement, read each weekday morning before the job, showing
no execution from the close to midnight
([reconciliation](reconciliation.md), "The executions proof"). Without the
proof by 09:00 New York any decision due is withheld
(`stale-account-snapshot`) and no order is placed.

What the job does with that answer:

- A 403 for the latest settled session is "not available yet on this plan"
  from the session's own day (so also on the evening of the session, after a
  boot catch-up or a run you start by hand) until 08:00 New York on the next
  trading day, including over a weekend or holiday. The job prints one line in the journal
  (`ti-data: session 2026-10-23 is not available yet on this plan ...; the
  next firing asks again`), writes nothing, exits cleanly and pages no one.
  The next firing asks again.
- A 403 that is still there at the 08:05 firing (or any run at or after 08:00
  New York on the next trading day) is a failure: the unit shows failed and you are paged, because the
  plan should have served the session by then (the plan lapsed, or the key is
  wrong). Check the plan and the key at the Massive dashboard, then
  `sudo systemctl start ti-data`. Started before an hour after that day's
  close, that run records the missed session and writes its file. Started
  later than that, it asks first for that day's own session, meets the
  same quiet 403, writes no stream and exits
  cleanly (which closes the incident, though the missed session is still not
  recorded). The next trading day's morning
  firing (06:05; on a Friday evening, the following Monday's, since the timer
  runs Monday to Friday and not at the weekend) writes one file holding both
  sessions. The timer also fires on a market holiday; that firing is usually the
  first after the session before it, so it fetches and writes that session
  (or waits quietly on a 403, since the failure hour is on the next trading
  day), and the next trading day's firing then finds that file and fetches
  only what is still missing.
- A 403 for any older session of a catch-up, for a session you ask for with
  `--session` that is not the latest settled one, and any other error (401, 429,
  500, a timeout), is a failure at every hour.

The evening firings the job once had (17:05, 18:05, 20:05) are gone: on the
free plan they could only fail, and a quiet failure is not worth having
three times a day. If you move to a paid plan, the timer can be changed back
to an evening time. On a paid plan the session is served in the evening, so
what pages is any error other than a 403 (a 401, 429, 500 or timeout), a 403
for an older session, or a 403 still there at or after 08:00 New York on the
next trading day; a 403 on the session's own evening is a quiet wait, and an
evening-only timer has no morning firing to ask again.

**The upgrade option.** Massive's Starter plan serves a session's prices the
same day after the close. It is your choice and costs money; nothing in the
system needs it. With it, the job could run in the evening (edit
`OnCalendar` in `ti-data.timer`, for example `Mon..Fri 17,18,20:05
America/New_York`, which is after the 4 p.m. close plus the hour the job
waits, then `sudo systemctl daemon-reload`; keep `America/New_York` or the
times are the server's own, which may be earlier; the IRA's job has its own
timer, `ti-data@.timer`), the file would exist a few minutes after
17:05, and the decision would not change: Boost still orders for the next
open either way.

**What it does, in order.**

1. Verifies the hash chain of every committed record in the Boost engine's
   durable log (the `-log` file of the run named by `TI_RUN` in the engine's
   `run.env`). Both Boost and Momentum do this before using the logged
   configuration, reading the configuration file or choosing a stream folder.
   A break stops the job and names the log and the first broken record.
   Nothing is published, even during warm-up. An uncommitted tail does
   not count.
2. Reads the verified log for the run's configuration hash and
   strategy version, and uses the run's name (the log's file name without `.log`; the
   run's *identity* is a separate thing, used only to find its folder) as the
   stream's correlation id, so the stream carries exactly the name the engine expects. The log's
   first input is the configuration the engine started with; the job refuses
   if `/etc/trend-investing/engines/boost.config` no longer agrees with it on
   the instrument, `warm_up_start` or an indicator length, since the stream
   would then carry the run's hash over a history built for another
   configuration. Before that comparison, the job picks the latest settled
   session, stepping back over one recorded as cancelled once Massive
   confirms it has no bars for it ("A session the exchange cancels",
   above), so when both are wrong an unsettled session is reported first.
3. Fetches from Massive, once, the whole-market bars of each session since
   the last stream it wrote, confirmed cancelled ones left out (one request a session,
   about 13 seconds each at the free plan's 5 a minute) and the splits and dividends of the last two
   weeks, and records them.
4. Checks every file it has already written for the run: each must still come
   out byte for byte the same from the recordings. If one does not, it stops
   (see "A file already written differs" below) and writes nothing. A split
   or dividend dated after a file never changes that file: prices are
   adjusted forward from `warm_up_start`, so an action changes only the
   sessions on and after its ex-date, and SPY's routine quarterly dividend
   goes into the next file without stopping anything (a test pins this for a
   dividend and for a split). Only SPY's actions matter to the Boost stream,
   so a revised figure for another ticker's dividend in the market-wide
   recordings is ignored; a revision of SPY's own is not (below).

   **What the check costs.** The job encodes the recordings once, from
   `warm_up_start` through the newest file's last session, and compares each
   file with its own sessions of that one encoding, so the check grows with
   the number of sessions, not with the number of files. A daily publication
   reads the history twice, once for the check and once for the new file.
   A firing that finds the day already written reads it once.

   **Historical timings with the previous grouped reader.** On the Mac mini,
   a warm-up from 2025-01-02 and ten daily files (447 sessions, about 11,000
   tickers each) took about 8 seconds to check, or 18 milliseconds per session
   per read. A whole daily run took about 16 seconds. The current reader scans
   nesting and checks each bar as it decodes it. Use elapsed times from the
   current job on the server to judge how close it comes to the unit's
   one-hour timeout. For the cost of streaming large action recordings, see
   "Memory the data job needs" below.
5. Writes the engine's input for the new sessions: SPY's bar, then the
   session close, for each session, to
   `/var/lib/trend-investing/data/streams/boost/<TI_RUN>/boost-<YYYY-MM-DD>.jsonl`,
   named by the last session it holds. Each file follows on from the one
   before it, to be read in date order. The adapter delivers each file to
   the engine ("What happens to the file", below).

**The file format.** One event per line, in the order they are to be
delivered. The `sequence` on each line is its position in that file (1, 2,
3, ...), not the engine's own input number. The engine numbers every input
of a run in one series, whatever it came from (the configuration, the Run
approval, fills, account snapshots, these files), so only the program that
delivers the files, which sends one input at a time and reads the engine's
answer, knows the next number: it is to replace each line's `sequence` with
it, stamp the line's `recorded_at` with the time it sends it, and send
everything else as written. The adapter
is that program ("What happens to the file", below). A file therefore
never claims a number another input could already have taken.

**The one-time warm-up.** The engine's 200-day average and its RSI need
history before the first decision. Before a run's first paper day, after the
engine has been started once (so its durable log exists), run the warm-up
once, with the configuration's `warm_up_start` date:

```sh
sudo systemd-run --unit=ti-warmup --collect -p User=ti-trader -p Group=ti-trader \
  -p LoadCredential=secrets:/run/trend-investing/secrets/units/data.env \
  /opt/trend-investing/bin/ti-data --data /var/lib/trend-investing/data \
  --config /etc/trend-investing/engines/boost.config \
  --engine-log /var/lib/trend-investing/engines/boost/<TI_RUN>.log \
  --backfill-from <warm_up_start>
```

The secrets rest on disk only encrypted (ADR 0028), so the credential is the
data job's view of the copy `sudo ti-unlock` decrypts into
`/run/trend-investing/secrets/`, which holds the Massive key alone: until you have unlocked, systemd refuses the command. The job runs as its own
transient unit and keeps running if your terminal closes: follow it with
`sudo journalctl -fu ti-warmup`, and wait for `ti-warmup.service: Deactivated
successfully.`; the file it wrote is the last path in that journal. At the
free plan's pace it takes about an hour and a half for a warm-up from
2025-01-02. The ordered, rehearsed steps around it are in
[the first dry-run day runbook](../runbooks/first-dry-run-day.md).

It records every session from that date (resumable: a second try fetches
only what is missing), checks there is no missing day and at least as many
sessions as the longest indicator window (200 for the trend average), and
writes the run's first file, holding the whole history. Any other date is
refused, because the indicators are seeded from the configured one.

**Memory the data job needs.** Each recorded session holds every instrument
Massive returns (about 10,000), but Boost reads one. The job therefore reads
a day's recording, keeps only the configured instrument's bar from it and lets
the rest go before it reads the next day. Memory holds at most one day's
recordings (two when both the grouped and the universe recording exist, as
they are held together to check they agree) plus the kept bars, in the warm-up and in every daily
firing alike (the daily firing re-reads the whole recorded history to check
the files already written, so it needs the same care). The split and
dividend recordings need the same care: each holds the whole market's
actions over its window (funds' monthly distributions included), but a
stream reads only its own instruments' actions. On the server the two-year
recording `dividends_2025-01-03_2026-10-23.json` is 96,151,003 bytes. The
job normally reads those recordings a row at a time and keeps only the actions of
the instruments it reads (with every copy of them, to check that two copies
of one action agree), so its memory no longer depends on a recording's
size: streaming a synthetic 97.8 MB recording of 390,000 rows peaks at
about 0.5 MB. Until 2026-12-01 it read each one whole, and memory grew with
the market's actions: on synthetic recordings with 150,000 such rows (about
37 MB), a no-op rerun of the Boost job (its session already written, so it
only checks the files) peaked at about 326 MB whole-process, and the
momentum stream at about 335 MB, the scale the data jobs reached on the
server on 2026-12-01 (440 MB and 477 MB). Measured on the same 150,000
synthetic rows, the Boost rerun now peaks at about 53 MB and the momentum
stream at about 93 MB at the real market's size (the same as without them),
and a test holds the extra memory that 40,000 other listings' action rows
may add under 2 MiB on Boost's daily firing, its rerun and the momentum
stream.

Fetching a window's splits and dividends holds about two pages of the
answer at a time, whatever its length. As each page arrives and passes its
checks, its rows are written to a temporary file in the data directory (the
system's temporary directory if the data directory does not exist yet), one
row per line, which has no name on disk, so a job that dies leaves nothing
behind. Once the whole answer has arrived the recording is written from that
file, the same bytes and digest as before, and installed as every recording
is ("When a file is installed", above). A refusal at any page installs
nothing, as before, and the temporary file goes with it. Fetching and
recording a synthetic 20-page answer of 390,000 dividends (a 50.3 MB
recording) peaks at about 24 MB, with or without a 429 retry in the middle;
holding every page until the write, as before 2026-12-31, peaked at about
190 MB. The temporary file is about the size of the recording, so the data
directory's disk briefly holds both.

The job keeps its own count and SHA-256 of what it wrote to the temporary
file, and checks the file against them as it writes the recording. A file
that has lost a row, gained one, had a value changed or ends partway through
a row is refused as corrupt ("the row spool does not hold the rows added to
it") and that recording is never installed. The two kinds are installed one
after the other, splits first, so a refused dividend file leaves the
window's splits recording installed and unchanged. A retry for the same
window verifies and keeps that recording and fetches only the missing
dividends. A different window can require both requests.

When writing the temporary file, the job refuses a row if any key or value
has a non-built-in type, including a subclass of a built-in type. It also
refuses more than 61 nested containers, counting the row itself as the first:
the recording file puts each row inside three more (the file's object, its
`record` and the row list), and a file nested more than 64 levels deep is
refused (below), so a deeper row is refused as it arrives rather than after
the whole answer has been fetched.

A single row larger than the 1 MiB value limit (below) is refused with the
same message as without the temporary file. The job writes and copies its
text a piece at a time, even when one string is that long or only the spaces
after commas and colons take the recording's row over the limit. To write
fields in canonical order, the job sorts references to their names. The
extra memory grows with the number of fields in each object still being
written. Spooling a synthetic row with 125,000 fields in one nested object
peaks at about 1.2 MB beyond the decoded page.

**Time spent reading actions.** Each stream encoding makes two passes over
each action recording, one to find the ids it needs and one to read their
rows. Each pass counts the nesting once before streaming (below). On a
separate synthetic 71 MB recording of 390,000 narrower rows, one pass took
about 3.9 seconds, including 2.4 seconds counting the nesting. Reading it
whole took about 0.8 seconds. Scaling by size gives about 5.3 seconds per
pass over the server's 96 MB recording, or about 11 seconds per encoding.
These are estimates for that one recording, not timings on the server.

- **Boost warm-up** makes three passes over an existing recording. It
  checks which dates the windows cover, then encodes the first stream.
- **Boost daily publication** makes five passes over an existing recording
  (about 26 seconds for 96 MB). It checks the windows once, encodes all
  published history once to verify it, then encodes the new stream.
- **Boost reruns** of an already published session only verify the history,
  so they take two passes.
- **Momentum** makes three passes over an existing recording when publishing
  (window check and new file) or two on a rerun (requested file), plus two
  more for each other published file it must re-encode because action
  recordings changed. These counts exclude the manifest's separate file
  hashes.

The job fetches new recordings after the window check. In addition to the
check before installation, each new recording takes two passes on a Boost
warm-up and four on a Boost daily publication.
If the exact window the job sets out to record is already on disk,
verifying its digest adds one pass over that recording.

Writing a recording holds no whole copy of its text either. The job encodes
the record twice, once for the digest and once for the file. It then scans
the temporary file and, for the streamed formats, reads it back a row at a
time before installing it. That check applies the 256 MiB whole-file limit
to every kind of recording ("When a file is installed", above), the same
limit the row-by-row verification and replay of the streamed formats apply
(below): a recording over it is refused before it gets its final name, with
an error naming the file and the limit. The job then removes the temporary
file; if that removal fails, the refusal says so and the `.part` file stays
for the orchestrator to remove. The job therefore never installs a
recording its own row-by-row reads would refuse for its size. The write test allows 2 MiB beyond the synthetic
200,000-bar record itself. Before the installation check was added, writing
that 22.9 MB synthetic recording took about 4 s and peaked at 0.2 MB beyond
the record itself. The earlier writer that held three whole copies before
2026-12-26 took about 0.7 s and peaked at about 76 MB. Writing a
10,000-instrument day (about 1 MB) took about 0.2 s with the step-by-step
encoder before the installation check.

A window's split and dividend
recordings found already recorded, on a rerun or when another job records
one first, are checked against their digests a row at a time too, so a
rerun's check of a synthetic 29.4 MB dividend recording peaks at about
0.5 MB (read whole, as before 2026-12-26, about 144 MB). The sectors job's
rerun check of the screener recording is a row at a time too (the iShares
recording is one text with no list of rows, so it is always read whole). A
backfill that finds a session's grouped bars already recorded, on disk or
written first by another job, checks them a bar at a time too: checking a
synthetic 26.5 MB grouped recording peaks at about 0.5 MB (read whole, about
148 MB).

When another job writes a split or dividend recording first, the job
checks that the header's `kind`, `from` and `session` match the file name.
On restart it makes the same check on each recording it finds for the
window before fetching either kind. When reading actions, the job also
checks the kind and file name before counting the window toward coverage.
Even with a valid digest, a mismatch stops the job for a person. The job
leaves the file and any recording of the other kind unchanged.

**Row-by-row verification and replay use the same recording checks.**
Before streaming action windows, screener rows or grouped bars, the job
checks the size of the open file. The limit is 256 MiB (268,435,456 bytes),
the same as for a paged download. A larger recording is refused as corrupt
with the file name and limit. Each pass reads at most one byte past the
limit if the file grows. The cap applies to the entire recording, even
when its digest is valid. Neither verification nor replay retries with
a whole-file read.

Before yielding any rows, the job rewinds the open file to byte zero,
scans the UTF-8 text in chunks and counts nested objects and arrays,
starting with the outer object. It refuses invalid UTF-8 or more than
64 levels anywhere in the file,
including inside a value hidden by a repeated field. It then rewinds the
same open file and checks one row or bar at a time. The reader compares
the open file's size and modification time with their starting values
at rewind and again before returning the header. A difference at either
check invalidates the recording. The pass that finds which dates an
action window covers uses the same checks.

A sector refusal or decision must fit in one buffered value, including
its digest. The reader opens a regular file without following a link,
reads at most one byte past its initial size and checks the nesting of
those bytes before decoding JSON. A change in size or modification time
during verification stops the check.

A single buffered JSON value, including one row, bar or field name, may
occupy at most 1 MiB (1,048,576 UTF-8 bytes). The other fields of `record`
together may occupy at most 64 KiB (65,536 bytes), counting the encoded
names and values, including quotes and escapes. The reader tracks strings,
escapes and nested containers across chunks. It stops at the value limit
even when a string never closes or a damaged field name makes the rows
look like a header field.

Both checks refuse a recording outside the writer's layout, even with a
valid digest. The document must contain a `record` object followed by a
`sha256` string. Field names must be unique and sorted in each object,
and the expected `rows` or `bars` must be a list. Malformed JSON or a
digest mismatch also makes the recording corrupt. The digest comes last,
so a failure invalidates every row already read from that file.

Momentum checks Nasdaq screener rows this way both on restart and when
encoding sector labels. Grouped replay keeps a session's bars only while
their timestamps pass the session check. At the first bad bar it releases
the earlier bars and drains the rest without keeping them, so a corrupt
digest still takes precedence over a bar error.

On synthetic sessions of 10,000 instruments, the job's Python-memory peak is about 10 MB
and its whole-process peak about 53 MB (a day with both recordings peaks at
about 16 MB of Python objects and so roughly 59 MB whole-process), the same for 150 sessions as for 456
(the two years from 2025-01-02), where before it grew with the history, to
about 1.1 GB at only 150 sessions. The budget is 100 MB for the job.
Fetching and recording 390,000 synthetic dividends (20 pages, 50.3 MB on
disk) now peaks at about 24 MB of Python memory, with or without a 429
retry of the eleventh page, because each page's rows are saved to disk as
they arrive (above). Historical measurement: until 2026-12-31 the job held
all the parsed rows until the write, and the same fetch peaked at about
190 MB, above the budget, growing with the answer at about 3.7 times its
size on disk (roughly 350 MB for the server's two-year dividend recording,
96 MB, above).
The 477 MB measured on the server on 2026-12-01 was before the job read those
recordings a row at a time. The batch jobs are still the kernel's first
victims when memory runs out ([the
server](server.md), "Memory"). If the server is short of memory anyway (the kernel's log,
`journalctl -k | grep -i "out of memory"`, shows the job killed), pause the
two big neighbours for the warm-up and start them again afterwards:

```sh
sudo systemctl stop ti-gateway ti-dashboard
# run the warm-up above and wait for ti-warmup.service: Deactivated successfully.
sudo systemctl start ti-gateway ti-dashboard
```

The Gateway logs in again when it starts, so the phone prompt may need
approving ("Unlocking the secrets after a boot" in [the server](server.md)).
The job loses nothing by the pause: it resumes from what it has recorded.
But while `ti-gateway` is stopped the joint account's adapter cannot reach
IBKR, so no order of that account can be sent: do not pause it when one is
due. `ti-gateway` is the joint account's Gateway only; the Traditional
IRA's is `ti-gateway@trad-ira`.

Massive's free plan reaches back two years only, so the Boost
configuration's `warm_up_start` must lie within the last two years. The
shipped dry-run file says 2025-01-02, a session inside that window with well
over the 200 sessions the trend average needs before the first dry-run day.
It stays inside the window until 2 January 2027. After that, a warm-up from
that date should still work (read from the code, not yet tried) on two
conditions. The old sessions and their splits and dividends must already be
recorded, because the job does not ask Massive for those again: so keep the
recordings. And no closure you recorded yourself ("A session the exchange
cancels", above) may be older than two years by then: a warm-up asks Massive
about each of those again, and a refusal stops it with no file written (a
test with a stand-in shows this; what Massive answers for a day that old has
not been tried). If
either fails, a warm-up needs a later date, which is a new configuration and
so a new run.
Your paper copy (`docs/runbooks/first-paper-order.md`, A5) keeps the same
value unless you choose another session inside the window with at least 200
sessions before the first paper day; a paper copy that keeps 2025-01-02
differs from the shipped file in its mode and account only.

A new engine run (a fresh `TI_RUN`) starts with no files and needs the
warm-up again; the recordings are already on disk, so it fetches only the
days since.

**A crash resume.** After a crash the engine is resumed under a new
`TI_RUN` ([durable log](../runbooks/durable-log.md), "Resume after a
crash"): a new log that holds a copy of the crashed run's records. It is the
same run, not a new one, so it needs **no** warm-up and gets no folder of
its own. The data job and the adapter both find the run's folder by the
run's identity, not by the log's name: its Run approval's ID (a paper run
always has one, the first run's stating the starting book; a dry-run first
run, which needs none, is known by its configuration and as-of time), which
the copied log carries. The folder is the one named after the run that began
the chain, the `TI_RUN` its warm-up was run for, and stays so through any
number of resumes:

- the data job writes the next day's file into
  `/var/lib/trend-investing/data/streams/boost/<first TI_RUN>/`, and every
  line still carries that first run's name, so the files already written
  still check byte for byte;
- the adapter, started on the new log, carries on with the files it had
  written down before the crash: whatever the crashed run had already
  recorded (it is in the copied log) is struck off and never sent again,
  the input it was waiting on is asked for again and answered from the
  copied log, and the rest of the batch goes to the resumed run, behind the
  snapshot already taken, once. If the copied log holds the
  batch's account snapshot but its paired reconciliation is still queued
  (the crash fell between the two), the adapter does not carry on. Its
  start stops with `... has no readable total_cash (unpaired)` before it
  sends anything; follow [the IBKR adapter](ibkr-adapter.md), "The book
  basis", for that stop. Once a fresh run has started, the old run
  can no longer be resumed: the engine resumes only the latest log in
  its folder (ADR 0027). If the fresh run marked the batch dropped but
  stopped before clearing it from the outbox, an adapter started against
  the old run's log stops before writing anything. **Restart the fresh
  run once** to finish the strike unless the batch holds a settled stream
  input. In that case leave it stopped for the developer (see “When a
  warm-up repeats a settled input” below).

Keep the first run's log (`<first TI_RUN>.log`) in the engine's folder
while its resumes run: the folder is matched to the run through it. If it
is missing, both stop, and say so from the resumed log itself: a log that
already holds committed delivered inputs (bars, session closes and the
data job's other inputs, and the adapter's account and broker snapshots and marks; an operator input such as a kill switch, the
approval and the configuration never count) holds copied history, which a
fresh run's log cannot, so the message says "the log <path> already holds
N committed delivered inputs beyond its configuration", N counting delivered
inputs only (market data and the adapter's snapshots and marks), that if it is a crash resume
of an earlier run you do not run a warm-up under this name, and that
the job writes nothing, stops for the owner, who puts that run's own log back
beside it as the engine wrote it; if a stream folder with no log beside it
exists, the message names it as the likely first run's. Never restore a
server snapshot for it, and never run a warm-up for the new name. A fresh run's log holds nothing but its configuration and approval,
and only that gets the "No warm-up yet" instruction (below). While the
first log is there, a warm-up run for the resumed `TI_RUN` makes no second
folder: it writes the next day into the first run's folder like any day. If
a folder named after the resumed `TI_RUN` exists anyway, once the first log
is back the data job and the adapter both stop, naming both folders ("more
than one stream folder"), as they do for any two folders of one run, the
one named after the running `TI_RUN` included. Move the one you made out of
`streams/boost/` (keep it, it is evidence) and start them again. A fresh run
after an earlier one (with your approval) is a new run with its own
identity: it never takes the earlier run's folder, and needs its own
warm-up.

Only the logs of folders in `streams/boost/` are read, and each one first
by its first records alone (its configuration and, for a fresh run, its
approval: the run's identity). A log whose first records name another run
is read no further. A log whose first records cannot be read (one an older
build wrote, or one damaged after its run ended) cannot be matched to any
run. The data job prints a `ti-data warning:` line (the adapter logs a
warning) naming its folder, and both stop, naming the skipped folders
("cannot be matched to any run"), whether or not a folder of the running
run's own name exists: the skipped log may be this resumed run's own first
log with a damaged head, and a warm-up for the new name would deliver the
whole warm-up again to a run whose log already holds it. Whatever the
logs turn out to be, the job writes nothing and stops: stop every data
timer, keep the logs and folders as they are and bring it to the owner;
never restore a server snapshot for it. What is then done with them is the
owner's decision. If this run is a crash resume, the owner finds the first
run's log, as the engine wrote it. Only if a log is an old run's and that
run has ended does the owner move its folder out of `streams/boost/` and
its log out of the engine's log folder
(`/var/lib/trend-investing/engines/<instance>/`, beside the running log),
keeping both as evidence in a folder outside both: a durable log is never
edited or deleted. A log whose first records name this run is read
whole: if it cannot be read, both stop, naming it ("names this run in its
first records but cannot be read"); keep that log as the engine wrote it and
bring it to the owner, with every data timer stopped and nothing written;
never restore a server snapshot for it.

A run is taken for a resume of the run whose folder it finds only when its
log begins with that run's records, copied exactly: `-resume` writes the
crashed run's records into the new log one for one under the same header,
so each keeps its `record_hash`, and the earlier log's committed records
are the first records of the new one, hash for hash, in the same order.
The data job and the adapter recompute the hashes of the copied records
in both logs, chaining them as the engine does. A mismatch between a
stored hash and the recomputed hash stops both. The data job also checks
every record the resumed run committed after the copy. If it reports
"does not follow its record hash chain", keep the named log as the engine
wrote it, stop every data timer, write nothing and bring it to the owner;
never restore a server snapshot for it. Never edit it.

The first run must also have committed more
than its configuration: the hash chain cannot tell a resume of a run that
committed only its configuration from a second start of the same run,
whose configuration record is the same, byte for byte. Otherwise both stop,
naming both logs ("nothing shows it is that run's crash resume"), the
message names the three cases below with the remedy for each, and nothing
is written or sent:

- **a dry-run first run started again without an approval** (same
  `run.env`, same configuration and as-of time; a paper engine refuses such
  a start itself, and a paper first run has an approval to tell it by): it
  has the first run's identity but not its records, and is never handed the
  first run's folder, record of files sent and stream without its own
  warm-up. Stop it, and start a fresh run with its own warm-up (a dry run
  needs no approval; a paper run needs its approval) ([paper
  trading](paper-trading.md), "Never start a run again without an
  approval");
- **a first run that crashed having committed nothing but its
  configuration**: nothing in the two logs tells its resume from a second
  start, so it is not taken for either. Nothing of it needs keeping: start
  a fresh run with its approval and its own warm-up;
- **a log that is not a copy of that run's records**: one that repeats the
  run's input IDs with other content, say, or a copy the engine is still
  writing (the data job ran while `-resume` was copying). It is not that
  run's resume: resume the crashed run's own log with `engine -resume`, or,
  if the engine was still copying, run the job again once it is listening.
  The check is against the first run of a chain of resumes, the one whose
  folder it is: a copy still being written is refused until it holds all
  of that run's records, and taken from then on, even while a later
  resume's records are still being copied behind them. That does no harm:
  the data job only learns which folder to write into, and writes market
  data under the first run's name, whatever the rest of the copy holds; the
  adapter reads the log only once the engine listens, when the copy is
  whole.

**What you see.** Each run prints the build it is (`ti-data <commit>`), then
the path of the file it wrote, or of the file that already held the session;
`journalctl -u ti-data` shows it. `ti-data --version` prints the build too. A
refusal prints `ti-data refused:` and the reason, exits 1, and the unit
shows as failed, which pages you once ([server](server.md), "A failed
unit"); a warm-up or another run you start by hand under its own name does
not page, so read its journal. The unit
is never skipped: before the job is installed each firing fails with a message
saying so.

**Before the first run.** With `--run-env`, the job waits if `run.env` is
missing, empty or all whitespace and there is neither a `.log` entry beside
it nor a run folder under this engine's streams directory (`streams/boost`
or `streams/trad-ira`). After the build stamp it prints
`ti-data: waiting for the account's first run`, writes nothing and exits 0
before reading the key. There is no page ([server](server.md), "The reporter
before the first run"). Either sign of a run makes missing or blank settings
a refusal. An unreadable, nonregular or oversized file (over 64 KiB), a
dangling link or a failure to inspect the folders also causes a refusal.

**What can go wrong.** The checks below stop the job before it installs a
new stream. The next firing or a manual retry (`sudo systemctl start ti-data`
once the cause is fixed) can reuse recordings already made. If the job
reports `NotDurable` after the hard link, the recording or stream is already
in place. Follow [Recording](#recording) before retrying.

- **No Massive key**: the line `MASSIVE_API_KEY=` in `secrets.env`
  (stored encrypted; edit it with `sudo ti-secrets edit secrets.env`) is
  empty or missing. The key is never
  printed, even when an error from Massive would contain it: it is replaced
  by `[MASSIVE_API_KEY]`.
- **The session has not settled**: only when a session is named with
  `--session` before its close plus an hour.
- **No warm-up yet** for the engine's run: the message gives the warm-up
  command's date. It is given only to a fresh run, whose log holds nothing
  but its configuration, approval and any operator inputs; a log that
  already holds committed delivered inputs is a crash resume whose first log is missing, and the
  message says to bring it to the owner instead (next, below).
- **A log that already holds committed delivered inputs, with no stream folder of its
  run** (a crash resume whose first run's log is missing from the engine's
  folder: "A crash resume", above): the data job and the adapter refuse,
  naming the log and its count of committed delivered inputs, and the stream folder with no
  log beside it as the likely first run's. Write nothing,
  stop every data timer and bring it to the owner, who puts the first run's
  log back, unchanged, and starts again; never restore a server snapshot
  for it, and do not run a warm-up under the new name.
- **The engine's durable log cannot be read** or its first input is not a Boost configuration.
- **The configuration file and the engine's log disagree**: the file was
  edited after the engine started. Put the file back as the engine started
  with it; an edited configuration is a new run.
- **Massive returns nothing for a trading day**, or a recording from an
  earlier day is missing: the run names the day. If a retraction was moved
  or damaged, [stop for a person](#a-recorded-retraction-with-a-bad-fetch-time).
  For a confirmed closure never recorded, follow "A session the exchange
  cancels" above. If you quarantined a bad grouped file, follow
  [Re-fetching one grouped file](#re-fetching-one-grouped-file). Otherwise
  leave the folder unchanged and stop for a person. Today the only
  backup is Lightsail's daily snapshot: up to a day old, and restoring one
  brings back the whole server as it was then, not one file, rolling back
  both accounts' records ([server](server.md), "Backups"). The same caution
  holds wherever this chapter says "from the backup".
- **A history shorter than the indicators need** at the warm-up.
- **The configuration is not usable**: "it is not a Boost configuration"
  (the engine's first input is another strategy's, or the file is), "warm_up_start
  ... is not an NYSE session" (pick a trading day), "--backfill-from ... is not
  the configuration's warm_up_start" (the warm-up takes that date only), or
  "session ... precedes the warm-up start". Correct the date you passed; the
  configuration is never edited after the engine started (an edited
  configuration is a new run).
- **A file already written differs** from what its recordings now give.
  Keep the published file and log unchanged. For each affected
  account, [start a fresh run after an earlier one](../runbooks/durable-log.md#start-a-fresh-run-after-an-earlier-one)
  with your approval, a new `TI_RUN` and its own warm-up.
  Boost checks every earlier file at each firing, so this stops its job
  immediately, naming the file. Massive may have published a split or
  dividend late, dated inside a file already written. Check also for an
  edited or missing file, a changed log header (the engine was restarted
  under the same run name with another build or configuration), or a new
  `ti-data` build whose encoder, calendar or adjustment arithmetic changed
  a byte of an earlier session. The job
  never rewrites a file and writes nothing more for the run, because the
  engine has already read the old one: a vendor's revision after delivery is
  your decision, not the job's. What to do: read the message, and for a late
  action check it against the fund's own notice. If it is real, the run's
  history is wrong from that date on: stop the engine, and start a new run
  (a fresh `TI_RUN`, `docs/runbooks/durable-log.md`) with its own warm-up,
  which builds the whole history with the action in it. If a file was edited
  or removed, keep the run's files exactly as they are, stop every data
  timer and bring it to the owner; never restore a server snapshot. If it began after a new
  ti-data build was installed, put the previous build back
  (`/opt/trend-investing/bin/ti-data`) and the job carries on; install a new
  build only together with a fresh engine run and its warm-up, or check it
  right after installing it, well before the next morning's firing. Keep a
  copy of the installed file first, since nothing else keeps the previous
  build: `sudo cp -p /opt/trend-investing/bin/ti-data /opt/trend-investing/bin/ti-data.previous`.
  To put it back:
  `sudo install -m 0755 /opt/trend-investing/bin/ti-data.previous /opt/trend-investing/bin/ti-data`.
  The check is Boost's warm-up command ("The one-time warm-up", above) with
  `--session <the last written session>` in place of `--backfill-from ...`.
  It tests the build that is installed, so run before the install it says
  nothing about the new one. It prints the file's path when that build
  reproduces every file of the current run, and `ti-data refused:` when it
  does not: then put the previous build back. The IRA's job uses the same
  program but has no such check of every file: run the same way it encodes
  again the file of the session you name, any others reached by a changed
  split or dividend recording and any unlisted newest file it recovers.
  Never edit a file or a recording to make them agree.
- **Two recordings give different figures for one dividend** (or split):
  both Boost and momentum print `ti-data refused: Conflict: dividends <id> differs between recordings`
  for a dividend, or `ti-data refused: Conflict: splits <id> differs between recordings`
  for a split. On a daily firing the job first checks the files it has
  already written, so the same conflict usually arrives wrapped. Boost's
  job says `ti-data refused: Refused: the run's files through <file> cannot
  be encoded again from their recordings (Conflict: dividends <id> differs
  between recordings); this stops the job for a person`; the IRA's says
  `ti-data refused: Refused: the run's file <file> cannot be encoded again
  from its recordings (Conflict: ...)`, with the same ending. When the part
  in brackets is a `Conflict: ... differs between recordings`, follow the
  steps below, not "A file already written differs". Massive changed its figure between two fetches whose windows
  overlap, and the job will not choose. For copies with the same Massive id,
  two copies conflict when they differ in a field that reaches the stream:
  a dividend's ticker, ex-dividend date or cash amount; a split's ticker,
  execution date, split-from or split-to amounts. A dividend's currency or
  type also counts, because they say what that cash amount is, though the
  encoder does not read them today. A revision to any other field,
  such as the declaration, record or pay date, is recorded and kept but
  does not stop the job; the first copy read still stands.
  Boost checks SPY's actions. The IRA's momentum stream checks every
  required or optional instrument (such as SPY, IEF, SHY or a held stock)
  and every listed universe member with a
  bar during the stream's sessions, including a stock that joins later.
  A revision to any of those compared fields for any of these instruments
  stops that job, even if the stock is never selected. A copy that moves an
  action onto or off one of these tickers also stops it. Revisions for other securities do not
  stop the job. Every action is still recorded and kept. Each daily
  run records the last two weeks of actions again, so an action Massive
  published some days before revising it is held, with the old figure, in
  every daily recording from its first appearance to the day before the
  change, and in the warm-up's recording too when its long window covers the
  ex-date. What to do:
  1. Find every recording that holds it:
     `grep -l '"<id>"' /var/lib/trend-investing/data/dividends_*.json`, and
     compare their `cash_amount` (and ex-date). The list is usually more
     than two files.
  2. Check the true figure against the fund's own published distribution
     notice.
  3. Move every recording that holds the wrong figure, unchanged, into
     `/var/lib/trend-investing/data/quarantine/` (create it, owned by
     `ti-trader`), the warm-up's included if it is among them. Moving only
     one leaves the others to stop the next run the same way. The job reads
     only the data folder itself, never `quarantine`, and never deletes or
     edits a recording. If the correct figure is in none of them, quarantine
     them all.
  4. Run `sudo systemctl start ti-data`. The windows the quarantined files
     covered are now missing, so the job fetches them again from Massive.
     Start `ti-data@trad-ira` as well if the Traditional IRA's job refused
     too (it alone, if only that job refused: Boost's checks SPY only). Both accounts'
     jobs read the same recordings, so moving one changes what each of them
     checks next; when it reaches more than 15 of the IRA's files (the
     warm-up's recording does), that job stops until you run it once by hand
     with `--reencode-all` ("A job for the IRAs", below). If
     Massive still gives the wrong figure, stop: the job can record only what
     Massive publishes, and the paper run waits while you decide.
  5. If the corrected figure falls inside a file already written, the run
     then stops at "A file already written differs" (above): start a new run.
     A quarantined recording also takes away every other action it holds.
     Massive publishes some actions late, so another stock's dividend may
     be in no recording but the quarantined ones, and the job does not fetch
     an old window again while another recording still covers its days. If
     the run then stops at "A file already written differs", move the
     recordings back first and look again before starting a new run.

### A job for the IRAs

The Traditional IRA's momentum engine gets its own instance of the same
morning job: `ti-data@trad-ira.service`, fired by `ti-data@trad-ira.timer`
(the Roth IRA's will be `ti-data@roth-ira` once it has a configuration).
Boost's `ti-data.service` and its timer are unchanged, and so is every byte
of Boost's stream (a test pins its bytes). The two jobs share the
recordings folder: a session either one recorded is not fetched again.

Why an instance per engine, not one job for all: each engine has its own
`run.env` and run, so one unit could not load both; a failure of the IRA's
job pages as `ti-data@trad-ira.service`, never as Boost's; and Boost's unit,
its paging and its schedule did not have to change at all.

**When it runs.** At 06:15, 07:15 and 08:15 New York time, Monday to
Friday: Boost's three mornings, ten minutes later, so Boost's job has
usually recorded the session's whole-market bars already and the IRA's job
reuses them. The two may still run at once (a catch-up after the server was
off, a start by hand, a long Boost catch-up still running at :15), and that
is safe: a recording the other job wrote first is used as it stands, never
fetched twice into the same file, and a 429 from Massive at the free plan's
5 requests a minute is waited out. Each firing reads the previous session (a test
checks every firing of 2026 and 2027). The free plan serves a session only
the next morning (`docs/live-trading/lessons-2026-10.md` L2), and an IRA
decides on the first session of a month from the previous session's
closes, so the month-end universe and the ranked stocks' histories are
written that morning, before the adapter's 09:00 cutoff. A month whose last
day is a holiday is read from the calendar: for May 2027 (Memorial Day is
Monday the 31st) the job firing on Tuesday 1 June reads Friday the 28th,
and the Go ranker calls it the decision session because the next session
is in June (a test runs exactly this). A 403 for the latest session's
grouped bars at 06:15 or 07:15 normally means a quiet wait. The job checks
for sector refusals again before waiting. A 403 still there at 08:15
fails the service.

**What it does, in order.**

1. Verifies the committed record hash chain in the IRA engine's durable
   log (the run named by `TI_RUN` in
   `/var/lib/trend-investing/engines/trad-ira/run.env`), as Boost's job does.
2. Reads the verified log for the run's
   configuration hash, strategy version and name, and refuses unless
   `/etc/trend-investing/engines/trad-ira.config` holds the same momentum and
   glide sections as the configuration the engine logged (the ranker reads
   the file, so an edited file would rank another market). The
   configuration must say `"universe_input": "compact"`. Before that
   comparison, the job picks the latest settled session (or checks that a
   named one has settled); it steps back over a session recorded as
   cancelled only later in the run, where Boost's job does that
   before its comparison.
3. Reads from the same log **which stocks you hold**: the positions of the
   engine's last account snapshot (version 3, 4, 6 or 7), or, before
   the first one, of the Run approval's starting book, plus every stock
   filled since. A fresh run approved without a starting book takes the
   previous run's book, so its holdings are read from the previous run's
   log, the one its approval names (checked by its final record hash, and
   so on back through earlier runs that did the same). Those get their own daily bars (`--optional`); nothing else
   does. There is no flag to name them, so a holding cannot be forgotten. A
   first run before its first reading holds nothing. A snapshot, fill or
   approval of another version, or a log whose record hash chain is broken
   (changed after the engine wrote it), stops the job, naming the log.
   Positions that are not a list, or a position without a non-empty text
   `instrument_id`, also stop the job (its quantity is not read here). The
   message gives the log line and the field, such as
   `positions[1].instrument_id` for the second position, without printing
   the position's contents.
   The log is read a line at a time, keeping a few fields of each input, so
   the memory it needs is its longest line (a day's universe snapshot, under
   1 MB) and a few hundred bytes an input, not the log: a test reads a year of
   daily snapshots inside the 64 MiB budget.
4. For the latest settled session, the job first records its sector labels.
   The sources serve only that session's files. This keeps the labels even
   if an earlier recording stops the job or Massive fails. A source that is
   down gives a warning. A refused vocabulary stops this firing before
   it asks the ECB or Massive, even with eligible earlier labels. See
   [Encoding](#encoding) for the evidence it saves. A recording already
   on disk that fails its checks stops the job. Between the next close
   and settlement, two verified recordings let the job continue without
   a fetch or a missing-label warning.

   Before asking the ECB, the job checks every shared refusal and decision,
   regardless of the session requested or the stream files it found. This
   lets a later firing save the latest labels even if an older refusal
   still blocks catch-up. A standing refusal or evidence the job cannot
   list, read or verify stops it. The job checks again before taking an
   unlisted file into the manifest, rebuilding the manifest, confirming
   a published file, creating the run folder and first manifest, and
   linking a new stream. It also checks before waiting for missing bars
   or labels. A refusal first seen at any of these later checks stops
   this firing even if a good pair has arrived too. The next firing can
   use the new labels. If a refusal disappears from a later listing,
   the job stops even if that refusal had already cleared. Recordings
   and any empty first manifest already written stay in place.

   The job asks the ECB for exchange rates for dividends paid
   in another currency ("Dividend currencies", below). A failed download
   gives a warning, but a revised or broken rate history stops the job.

   The job checks the run's folder against its **manifest**, `manifest.json`
   beside the files, which the job writes whole each time it publishes one:
   each file's name, first and last session, length and SHA-256, the
   sessions in it written without a universe, and the split and dividend
   recordings the files were last checked against. A file truncated,
   changed or gone (the newest included) stops the job; it is never written
   again from today's recordings and holdings. The files must form one
   unbroken chain from the warm-up. A newest file that the manifest does not
   list yet (the job stopped between the two writes, or a directory sync
   after its link failed with `NotDurable`) is taken in only if it
   encodes again byte for byte. Before taking it in, the job checks the
   sector files from seven calendar days before its first session through
   its last, even for sessions written without a universe. A bad recording
   or a change to that set of files before the encoder lists them
   keeps the file unlisted and stops the job for a person even after the
   next session settles. When the checks pass, the job syncs the folders
   and writes the entry to the manifest before linking any other file.
   A second sync failure still leaves only one file unlisted. If the sync of
   the file's folders fails, the firing stops with `NotDurable`. If the
   manifest write fails, it stops with the operating system's own error
   (not `NotDurable`). Either way nothing more is linked. If the write
   failed before the manifest was replaced, the next firing takes the file
   in again. If the manifest was replaced and only the sync of its folder
   failed, the file is already listed and the next firing reads it as
   listed. One run of the instance's job at a time
   holds its lock (`streams/trad-ira/.ti-data.lock`). A run that finds it
   held writes nothing and exits before checking refusals, even when
   one stands. It succeeds quietly until 08:00 New York on the
   trading day after the latest settled session, even if you asked for an
   older `--session`. From 08:00 that day it fails, including a start by
   hand before the 08:15 firing. On a weekday holiday the 08:15 firing
   still falls inside the wait, so it writes nothing and succeeds.
   The manifest is written before the run's first file too, so a stop between the two is
   taken in the same way. The requested file of a firing
   that finds its session already written is always encoded again.
5. Records whole-market bars once for each session since the run's last
   file, skipping bars Boost's job already recorded. For a session cancelled
   with `retract`, it asks Massive only to confirm there was no trading.
   Without confirmation it publishes no new stream ("A session the exchange
   cancels", above). Any sector labels, ECB recordings or manifest entries
   saved in step 4 stay in place. If the latest session was cancelled, the
   job uses the last real close before it and writes that file if needed.
   The file takes the date of the real close. The next file begins after
   the cancelled day and carries its retraction (see "Cancelled sessions,
   one rule" below).

   Just before building the universes, the job lists the sector files
   so it sees labels that arrived during the ECB request or the bar downloads.
   It checks every sector file from seven calendar days before the first
   new session through the last, even if the other source is missing.
   Both the job and the encoder require dates in sector filenames to be
   exactly `YYYY-MM-DD`. An incomplete directory read, a bad name or a
   failed recording check stops publication for a person. The same applies
   if a grouped or universe lookup fails, or if a session with both labels
   still lacks a universe when the job lists omissions.
   For each session with labels from both sources within the week up to it,
   the job records the common-stock listing dated that session with the
   same bars, so the two recordings agree. If every firing on the first
   morning of a month failed, the next morning's
   catch-up still writes the month-end universe and histories. A session
   with no labels within a week gets no universe. These fallback rules
   apply only if the refusal checks pass. For the latest session
   the labels can still be fetched until its next close, so before 08:00 on
   the next trading day (the firings at 06:15 and 07:15) the job holds
   the stream and the next firing asks again (`the sector labels of ... are not
   recorded yet`). From 08:00 on (the last morning firing at 08:15, or a run
   you start by hand after 08:00) it writes the file without that universe, one warning line names
   every session left without one, a decision on any of them is withheld
   (`missing-universe`) and the next mornings carry on. A published file is
   never rewritten, so a month-end universe published without its labels is
   lost for good: that month is withheld and the next decides afresh; a
   later firing that finds the file says so. Then the splits and dividends
   of the last two weeks, as Boost's job does.
6. Checks the files already written that a split or dividend recording
   which appeared, changed or went since the manifest's check could reach
   (those ending on or after the earliest window among them: this firing's
   own two-week window, Boost's, or one another account's backfill recorded
   long ago), each encoded again alone, with the holdings its own bars name.
   One that differs stops the job ("A file already written differs",
   above). Each takes a whole-history encoding, so the job limits this
   check to 15 files. More (a backfill reaching far back) stops the job with a line
   naming the recordings, and you run it once by hand with
   `--reencode-all` (the warm-up command below with `--reencode-all` in
   place of `--backfill-from ...`). This lifts the limit only for files
   those recordings reach.
7. Writes the compact stream for the new sessions, exactly what `encode
   --ranker` writes for them (a test compares the bytes, on the recorded
   fixture of the compact stream above): the calendar from the run's base,
   SPY, IEF, SHY and the holdings' bars, the session's universe snapshot,
   and on a month's last session the 500 ranked stocks' histories, to
   `/var/lib/trend-investing/data/streams/trad-ira/<TI_RUN>/trad-ira-<YYYY-MM-DD>.jsonl`.
   Here `<TI_RUN>` stays the first run's name after a crash resume.
   Before ranking, the job compares the encoder's listing with the sector
   files it checked in step 5, including the seven-day look-back. If a file
   appeared, disappeared or changed identity (inode, size or modification
   time), the job refuses the stream even if older labels are still valid.
   For a new stream the encoder lists the universe recordings itself, once,
   before its first pass, and the job compares the sessions missing a
   universe in that listing with the omissions it proposed. If a universe
   arrived or disappeared after the job proposed omissions and before the
   encoder took its listing, for example while the job recorded splits and
   dividends, the job refuses the stream. A universe that arrives after the
   encoder's listing is not read, under the compact stream's rule that
   every read uses the listing taken at the start ("The compact stream
   (`--ranker`)", above), so it changes nothing; one listed and then
   removed or replaced before one of its reads refuses the stream ("...
   disappeared during the encode", "... changed during the encode").
   Only replay of a published file keeps its original omissions regardless
   of later arrivals.
   Before the adapter can see the file, the job compares the sessions
   missing a universe in the temporary stream with the list it will put in
   the manifest. If they differ, for example because a universe file
   disappeared, the job stops for a person without publishing or listing
   the new stream.
   The ranker is `/opt/trend-investing/bin/universe-rank`, run on a
   private copy of the configuration checked against the engine's log, so
   a file edited while the job runs cannot change the ranking. The stocks
   left out for bad data are named on stderr after the file is written.

**Cancelled sessions, one rule.** A file covers its sessions from first to
last and is written under exactly the retractions recorded for sessions on
or before its last, and every later check of it encodes it the same way. A
retraction of a later session travels with the next file: its calendar and
a `market.session.retracted` right after it, before any session closes. So
a closure announced days ahead, or one recorded before a delayed file is
written, leaves that file with the rules' calendar through the cancelled
day, and the next file brings the retraction. A retraction of a session on
or before a file's last, recorded after the file was published, changes a
stream the engine has already read: the job stops for a person ("A file
already written differs", above; when it is the file's own first session,
the message reads "... begins at ..., but a retraction of ... was recorded
after it was published"; a cancelled day recorded with bars stops it too). The firing's session is the last real close on or before the
latest settled session; when its file exists, the firing returns it
unchanged, after every check a new session's firing makes.

**Memory.** The stream is the one-session-at-a-time path above, inside the
same 64 MiB budget; a test runs this job's warm-up and daily firing, with
the real Go ranker, on the two-year fixture of 2,000 stocks. On the server
each new session has two recordings (Boost's whole-market bars and the
universe), which are read together to check they agree: about 6 MB more at
the real market's size, still inside the budget. The engine's durable log
is read a line at a time, keeping only a few fields of each input (step 3),
so its growth (about half a megabyte a day of universe snapshots) does not
grow the job's memory: the same test reads a log of a year of daily
snapshots inside the budget.

**The one-time warm-up.** Once the IRA engine has been started for its run
(so its durable log exists) and before its adapter delivers anything, run
the warm-up once. Unlike Boost's configuration, the momentum configuration
names no start date, so you choose the run's **base**, the first session of
its history; every later file is adjusted from it. Use `2025-01-02`: Boost's
warm-up has recorded every session since then, so only the days the IRA
needs beyond them are fetched, and it leaves well over the 260 sessions a
ranked stock's history needs before the first decision (and SPY's 200).
Massive's free plan reaches back two years only, so a base for a later run
must still lie within two years of the day its warm-up runs, unless its
sessions and their splits and dividends are already recorded and no closure
you recorded yourself is older than that, as for Boost ("The one-time
warm-up" under "The daily data job").

```sh
sudo systemd-run --unit=ti-warmup-ira --collect -p User=ti-trader -p Group=ti-trader -p RuntimeMaxSec=4h \
  -p LoadCredential=secrets:/run/trend-investing/secrets/units/data.env \
  /opt/trend-investing/bin/ti-data --engine momentum --instance trad-ira \
  --ranker /opt/trend-investing/bin/universe-rank --data /var/lib/trend-investing/data \
  --config /etc/trend-investing/engines/trad-ira.config \
  --engine-log /var/lib/trend-investing/engines/trad-ira/<TI_RUN>.log \
  --backfill-from 2025-01-02
```

Follow it with `sudo journalctl -fu ti-warmup-ira` until `ti-warmup-ira.service:
Deactivated successfully.`; the file it wrote is the last path in that
journal. Until the warm-up has run, each morning firing of the run is
refused with a message naming this command (and pages). Before the IRA
engine's first run, the same quiet wait as for Boost applies only with
`--run-env`, missing or blank settings, no `.log` entry beside them and
no run folder under `streams/trad-ira`. The job prints the waiting line,
writes nothing and exits 0.

**Who delivers it.** The IRA's own adapter, `ti-adapter@trad-ira`, started
after the warm-up (it refuses to start until the run's folder exists), picks
up each file of the run's folder and delivers it to the engine behind one
reading of the account, as Boost's adapter does. On a month's last session,
where the file carries the ranked stocks' histories and no bar for a stock
newly picked, the adapter marks every ranked stock at its close in that
session's universe snapshot, with the IBKR contract it resolved for it, so
the engine has a mark for every name it can decide before the session closes
([IBKR adapter](ibkr-adapter.md), "Contracts and marks for an IRA"). The
whole order, engine, warm-up, adapter, then the daily firings, is
`docs/runbooks/first-dry-run-day.md`, "The Traditional IRA".

**What can go wrong.** As for Boost's job (above), and also:

- "it is not a momentum configuration", or "its universe_input is
  'bars'": the IRA's file or its logged configuration is another
  strategy's, or reads the bars stream; the job writes the compact stream
  only.
- "the momentum configuration ... is not the one the engine's durable log
  ... holds": the file was edited after the engine started; put it back.
- `NotDurable` or `NotCleanedUp` naming a `sectors-iwv_` or
  `sectors-nasdaq_` file: the labels are recorded and the file is in place,
  but its folder sync or the removal of its temporary file failed. The job
  and `marketdata sectors` give the recovery instruction before the paths.
  For `NotDurable`, confirm the recording reads. For `NotCleanedUp`, keep
  the recording and remove only the named temporary file after fixing
  the fault. In either case, do not record the file again. The job
  stops before any request to Massive and publishes no new stream. Follow
  "When a file is installed" ([Recording](#recording)), then start the job
  again (`sudo systemctl start ti-data@trad-ira`): it reads the recorded
  labels and fetches only the sector sources still missing for that
  session, possibly none.
- “the sector recording of ... is refused” follows “this stops the job
  for a person” and the timer and owner instructions. If the message
  names a `sectors-iwv_` or `sectors-nasdaq_` file, the job cannot look
  up the path, the path does not resolve to a regular file, or the job
  cannot verify the digest, kind, source, session,
  fetch window or layout of the holdings text or screener rows. Reasons
  include `invalid screener row`, `the screener response has no 'sector' field`,
  `duplicate field` or `expected an object holding a "record"` for IWV,
  and `has an invalid source URL` or `has fetch time ...` for a bad header.
  Stop every data timer (`ti-data.timer` and each `ti-data@*.timer`) at once.
  Listing the session in the manifest does not clear the stop. Each firing
  for the latest settled session checks its recordings again. Even after
  the next session settles, a new or unlisted stream whose seven-day
  look-back includes the damaged recording still stops the job. If the
  encoder sees a different sector listing, the job gives the same stop
  instruction and names the file that changed. Replay also stops if it
  needs a refused recording and identifies the stream being checked.
  Leave the file unchanged and show the owner the file and the reason
  for refusal. Restore only from a
  separate, unchanged copy of the recording files with all data timers
  stopped. Never roll the server back to a snapshot for it.
- **“every IRA firing is held”** names each standing
  `sector-refusal_<D>.json` and the next trading session's close in New
  York. The source answered but none of its unambiguous labels mapped.
  The short Pushover page omits the journal text. Read the full private
  alert or the service journal immediately for the earliest deadline
  and what to do, including any instruction to stop the timers. The
  alert keeps only the first 300 characters of the last journal line.
  Check the service journal for the full list of holds.

  If this firing's own download was refused, **stop every data timer**
  even if the refusal was saved or has since cleared. Keep the recordings
  and show the owner the error. The standalone `marketdata sectors` command
  puts both instructions before the refusal details on one line of
  standard error. A later firing that only finds an existing
  hold needs no additional timer shutdown.
  “Already stands” means the first refusal still blocks recovery. “Is already
  recorded” means a verified pair or an owner decision already cleared the
  first refusal. The new failed download still stops this firing.

  **Whenever a sector error calls for a timer stop**, record which timers
  are active and which are enabled. For `ti-data.timer`, `ti-data@trad-ira.timer`
  and `ti-data@roth-ira.timer`, check `systemctl is-active NAME` and
  `systemctl is-enabled NAME`, then run `sudo systemctl disable --now NAME`
  for each. Verify each is inactive and disabled. Check for running jobs
  with `systemctl list-units 'ti-data*.service'`. Stopping a timer leaves
  an already running job free to publish.

  Avoid rebooting or running `deploy/provision.sh` until clearance.
  A reboot starts stopped timers that remain enabled and can trigger
  missed runs immediately. Provisioning enables and starts all three
  timers even if you disabled them. Recheck after any reboot or
  re-provisioning. Disable and stop the timers again if needed, then
  check for running jobs and newly published files in the run folders
  before continuing. Preserve the original timer settings for recovery.

  **When you are alerted.** A `ti-data@` service firing that encounters
  the refusal fails with exit 1. Its first failure in an episode triggers
  the data-job page through `OnFailure=`. Further failures in that
  episode send no hourly reminder. A successful run ends the episode.
  Running `ti-data` or `marketdata sectors` directly has no such alert.
  A busy instance lock before the 08:00 deadline means exit 0 and no
  page from that firing. Inspect the lock holder, which may be a manual
  command. A service firing that still finds the lock held at or after
  the deadline fails for the lock itself.

  **What to do.** The record holds D's input and every later input for
  both IRAs even past the 09:00 cutoff. Clear every standing refusal
  before running an older `--session` by hand. While a refusal stands,
  the IRA jobs cannot publish, sync, list or reconfirm a stream, even
  during warm-up or manifest recovery. The hold survives an outage and
  the 08:00 deadline for publishing without a universe (ADR 0026, note
  of 2026-12-31).

  - **Before the close shown**, retry while D's labels are still available.
    If the **first warm-up** stopped before publishing a stream, the owner
    repeats the original warm-up command above with the same `--backfill-from`
    date. Keep any empty first manifest. Without a stream, the timer and
    an ordinary service start both stop before trying the download.
    If the run already has a stream, start its service by hand with
    `sudo systemctl start ti-data@trad-ira` (substitute the IRA's instance
    name). Keep stopped timers off during recovery. Both of D's label
    files must verify and together supply at least one unambiguous
    mapped label.
  - **At or after that close**, bring the evidence to the owner if the
    refusal still stands. The job accepts a `sector-decision_<D>.json`
    bound to the refusal's digest, with a reason and a decision time
    between that close and the check, inclusive. The owner's
    `marketdata accept-earlier-labels --session D --reason TEXT` command
    is still pending in this build. Do not create a decision by hand.
    Keep both records. A decision permits the usual fallback. A download
    completed in time can finish validation after the close and supply
    D's own labels instead.

  **If D was already published**, check both run folders, including
  unlisted files. An adapter may have taken the file and cannot recall
  it. Clearing the refusal preserves the byte-for-byte replay check
  and any original omission of the universe (ADR 0027). If new labels
  change the bytes, follow “A file already written differs” above.

  **Restart the timers you stopped** only after an IRA run confirms
  every hold is clear and the owner has resolved any replay differences.
  After a decision, repeat the service start or first warm-up above.
  Check the journal for the resulting stream path. A quiet wait can
  also exit 0. Run `sudo systemctl enable NAME` only for previously
  enabled timers. For each previously active timer you noted, run
  `sudo systemctl start NAME`. Check that `systemctl is-active NAME`
  says `active` and verify the next firing with `systemctl list-timers NAME`.
  If a firing was missed, check the corresponding service's journal for
  catch-up. If sessions are still missing, start that service by hand
  (`sudo systemctl start ti-data.service` for Boost or the IRA service
  above) and verify the missing sessions in the stream.

  **Between instances**, another job can record a refusal after the
  last check but before the stream link or manifest rename. That one
  publication can get through. After a successful stream write the job
  updates the manifest without another refusal check. Recovery of an
  earlier unlisted stream waits while a refusal stands.
  The next firing stops if the refusal still stands. Keep the published
  file unchanged.
- **“sector refusal missing from a later listing”** means a refusal the
  job saw or recorded is now missing. The next firing may have no record
  to stop it. Stop every data timer, leave the evidence unchanged and
  show the owner the missing filename.
- **“the refusal could not be recorded”** means the job stopped before
  installing the record. Stop every data timer, keep the message, fix
  the disk fault and show the owner. If the recordings folder cannot
  be listed or a refusal or decision cannot be checked, stop every data
  timer, leave all files unchanged and show the owner the named path.

  The job puts the timer and owner instructions before the error details.
  If a refused download also reports a hold, the earliest deadline comes
  before those details too. To keep the message on one journal line, the
  job escapes line breaks and other non-printable characters in sector
  paths, filenames, listing errors, validation errors and download refusals.
  The job limits each path or error detail to 1,024 characters. If a
  recording path would crowd out the filename or reason, the job shows
  those first and shortens the directory separately. Download refusals
  and failures after installation keep the full details so you can find
  the exact temporary file if cleanup failed. Read the service journal
  for the full line.
- **`NotDurable` or `NotCleanedUp` naming a refusal** means the record
  is installed. Stop every data timer and keep the message. Follow
  [When a file is installed](#recording). After a
  failed directory sync check that the record reads and fix the disk.
  After a cleanup failure remove only the named temporary file once the
  fault is fixed.

  A kill before the link can leave only a `.part` file. A failed install
  or a power cut that loses the unsynced name can likewise leave no
  refusal. Only another download with the bad vocabulary can record it
  again. An HTTP 503 cannot, and the job can then publish from earlier
  labels. No new download for D can start at or after the next close.
- `cannot list sector recordings in ...` or `invalid sector recording name ...`
  means the job could not read the whole directory or found a filename
  outside the exact date format. Follow the sector recording stop above.
- `... cannot be looked up (...)` means a grouped or universe file lookup
  failed. `... is missing despite labels from both sources` means a session
  that should have a universe lacks one. Stop every data timer, keep the
  recordings unchanged and show the owner the named path.
- `the encoder's sector listing disagrees` or `the encoder's listing
  disagrees with the proposed without_universe` means the named recording
  changed or its presence differs between checks. Stop every data timer,
  keep the recordings unchanged and show the owner the error.
- `cannot read recordings for the stream` means the encoder could not read
  its inputs. `without_universe does not match the temporary stream` means
  the missing snapshots differ from the omissions the job would record.
  Publication stops. Stop every data timer and show the owner the error
  with the recordings unchanged.
- "the sector labels of ... are not recorded yet": there is no file from
  iShares and Nasdaq both for this session or any day in the week before it,
  so they have been failing for about a week. A single morning with a
  source down usually gives only the warning "the sector labels of ...
  were not recorded" and the job uses the week's last labels. A standing
  refusal blocks that fallback and publication without a universe.
  Otherwise, before 08:00 the job
  holds the stream and the next firing (or `sudo systemctl start ti-data@trad-ira`)
  asks the sources again.
- "no universe is recorded for ... session(s)": the labels were still
  missing at the 08:15 firing (or a start after 08:00), so the file was
  written without that session's universe. A published file is never
  rewritten: that session's universe is lost for the run, a decision on it
  is withheld as `missing-universe` ([momentum universe](momentum-universe.md)),
  a start after that changes nothing, and the next mornings carry on. The
  remedy is to keep the sector sources healthy (a renamed column or page
  needs a new build), not to run the job again.
- "cannot read holdings: account.snapshot version ..." (or a fill's or an
  approval's), or "does not follow its record hash chain": the engine's log
  holds an input this build does not read, or was changed after the engine
  wrote it. Nothing is written. For a version this build does not read,
  install the build that reads it; for a log changed after the engine wrote it,
  keep it as it is, stop every data timer and bring it to the owner (never
  restore a server snapshot for it).
- "the run's files are not one unbroken chain", "... is missing: the job
  published it", or "... changed since it was published": a file the job
  wrote for the run is gone or changed. Write nothing and stop: stop every
  data timer (`ti-data.timer` and each `ti-data@*.timer`), run neither
  `provision.sh` nor a server restart while it waits (either one starts
  the timers again), keep the file as it is if it is there, and bring it
  to the owner. The message says the same: "write nothing, stop every data
  timer, keep ... and bring it to the owner; never restore a server
  snapshot for it". The backup is the whole-server snapshot ("Backups" in
  the server chapter), so a restore rolls back both accounts' records.
  Never write the file again.
- "the IBKR adapter would refuse ...": the job checked a new file as the
  adapter would and did not list it. "A file the adapter would refuse",
  below, says what is left on disk and what to do.
- "holds stream files but no manifest" or "the run's manifest ... cannot
  be read": never restore `manifest.json` from the backup (the
  whole-server snapshot, which rolls back both accounts); the message
  says so too. Write nothing and stop the data timers as the
  "... is missing: the job published it" entry above says, and bring it
  to the owner. The owner rebuilds the manifest and starts the timers
  again only once the rebuild succeeds. The rebuild is the warm-up command
  above with `--rebuild-manifest` in place of `--backfill-from ...`. It
  takes in every file in chain order, each only if it encodes again byte
  for byte and the adapter would not refuse it, and
  refuses, writing no manifest, if any differs (then the run's history no
  longer comes from its recordings: start a fresh run with its own warm-up),
  or if a split or dividend recording appears while it runs (run it again).
  Before it writes the manifest it reads the engine's log again and checks
  the files against it: if the newest file was lost with the manifest, the
  files left still form an unbroken chain, and a manifest rebuilt from them
  would end one file early and let the next firing write that session
  again. So it refuses, writing no manifest, unless the newest stream file
  ends at or after the last session the engine's log has read (the newest
  session of any bar, universe, history or session close it has committed,
  so a session whose bars it read but whose close it did not still counts;
  the adapter may not have delivered the newest files yet, so a file the log has not
  read is taken in): "--rebuild-manifest refused: the run's newest stream
  file ... ends at ..., before ..., the last session the engine's log ...
  has read, so a file the job published is gone; write nothing, stop every
  data timer, keep the run's files as they are and bring it to the owner;
  never restore a server snapshot for it". It also refuses unless every
  market-data input the log has committed is in a file left: a file opens
  with its calendar, and a retraction may be the first thing the engine
  reads from it, so an engine that committed only those from the newest
  file before it was lost has read no session past the files left
  ("--rebuild-manifest refused: the engine's log ... has read the input
  ..., which no stream file of the run holds, so a file the job published
  is gone", with the same remedy). A log it cannot read refuses
  the same way ("--rebuild-manifest refused: the engine's log cannot be
  read to check the run's files against it: ..."), and so does a log
  holding a market-data input whose session cannot be read ("... whose
  session cannot be read") or one of a kind this job does not write ("...
  of a kind this job does not write, so the session it belongs to is not
  known": an input kind from a newer build, say, which may belong to a
  session it cannot see). If every stream file was lost with the manifest,
  the run's folder is empty but its log has read sessions, or only a
  calendar or retraction: both the rebuild
  and the warm-up refuse, writing nothing ("--rebuild-manifest refused: the
  run has no stream file, but the engine's log ... has read sessions
  through ... (or "has read the input ..."), so the files the job
  published are gone and no warm-up is
  to be run for the run", or the same after "nothing is written for the run
  ..." for the warm-up), since a warm-up would write again the history the
  engine has read; keep the run's folder and the engine's log as they are.
  Either way the timers stay stopped and the owner decides; usually the run
  is replaced by a fresh run with its own warm-up.
  It refuses while the manifest can be read ("--rebuild-manifest refused:
  the run's manifest ... can be read"): a file the manifest lists that
  is gone is never forgotten by a rebuild: write nothing, stop the data
  timers, and bring it to the owner, as the message says.
- "the run's manifest lists ... which is not that file's name or a span of
  sessions", "the run's manifest ... does not list one unbroken chain of
  files", "ends at ..., not at the ... its manifest lists", or "manifest
  without_universe does not match its sha256-checked stream": the manifest
  reads, so it stays the record of what the job published and
  `--rebuild-manifest` refuses it. Leave `manifest.json` and the run's files
  unchanged and bring it to the owner; never restore a server snapshot for
  it (the backup is the whole server, so a restore rolls back both
  accounts' records).
- "split or dividend recordings appeared or changed ... more than one
  firing checks": run the job once by hand with `--reencode-all` (it names
  the recordings); if a file then differs, see "A file already written
  differs".
- "another run of the trad-ira data job holds its lock" means this run
  wrote nothing. If the message ends with "the latest settled session's
  wait ended at 08:00 New York on ..., so this run fails", the wait in
  step 4 has expired. A scheduled firing that fails pages, normally
  at 08:15 on a trading day. During the wait this run succeeds quietly.

  The lock does not identify its holder. The scheduled instance service
  (`ti-data@trad-ira.service`) pages on failure and has a one-hour timeout
  (`TimeoutStartSec=1h`). A transient warm-up or manual run started as
  above has no `OnFailure` page and stops after four hours
  (`RuntimeMaxSec=4h`). Either can hold the lock. Check both and read
  their journals, substituting the actual transient unit name if different.

  ```sh
  systemctl status ti-data@trad-ira.service
  systemctl list-units --all 'ti-warmup-ira*'
  sudo journalctl -u ti-data@trad-ira.service
  sudo journalctl -u ti-warmup-ira.service
  ```

  Verify that the session's file was published before the 09:00 New York cutoff.
- A month's last session cancelled after the session before it was written:
  that earlier session becomes the decision session once the retraction
  arrives with the next file, but its file was written, under the rule
  above, without the month's histories (the ranker then saw a session
  still to come in the month). The engine withholds the month
  (`histories-missing`, [momentum universe](momentum-universe.md)). Nothing
  repairs it automatically; the next month decides as usual. Recording
  the closure before that earlier session's file is written does not help
  either, by the same rule.
- "... is retracted, but Massive has bars for it", or "... does not confirm
  that the day had no trading": a cancelled day is not confirmed, so no new
  stream is published past it. "A session the exchange cancels", above,
  has the steps.
- "... is retracted, but its grouped bars are recorded": a session was
  cancelled after its bars were recorded. Check which is true; a wrong
  retraction is moved to `/var/lib/trend-investing/data/quarantine/` as for
  a wrong action recording.
- "cannot read holdings: ... previous log ...": the fresh run took the
  previous run's book, and that log is missing, present but unreadable, or
  not the one its approval names. If the log is there but is not the one
  the approval names ("the previous log ... is not the one the Run approval
  in ... names"), keep it as it is, stop every data timer and bring it to
  the owner; never restore a server snapshot for it. If it is missing or
  cannot be read ("cannot read holdings: the run of ... takes the book of
  the previous run, whose log cannot be read: ...; write nothing, stop
  every data timer, keep the logs as the engine wrote them and bring it to
  the owner; never restore a server snapshot for it"), never edit it: keep
  everything as it is and bring it to the owner. Only a log you moved
  aside unchanged may be put back beside the run's log.
- "the ranker refused" or "did not answer within 60 s": `universe-rank` is
  missing, from another build, or given another configuration
  ([momentum universe](momentum-universe.md), "What can go wrong").
- `ti-data refused: Conflict: dividends <id> differs between recordings`
  or `ti-data refused: Conflict: splits <id> differs between recordings`
  for an IRA instrument or universe member: the
  momentum stream checks actions for its required and optional instruments
  and every listed universe member with a bar during its sessions. A
  revision to a dividend's ticker, ex-dividend date, cash amount, currency
  or dividend type, or a split's ticker, execution date, split-from or
  split-to amounts for one of them stops the job, including a stock that
  joins later or is never selected. Other field revisions, such as the
  declaration, record or pay date, are recorded and kept but do not stop
  the job; the first copy read still stands. Use the quarantine steps
  above. Revisions for securities outside that set do not stop the job.
- "--backfill-from ... is not the run's base": a warm-up date given again
  later must be the run's own base.

**Checking it the day it is installed.** Run these on the server right
after installing the build, the same day, not the next morning
(`docs/live-trading/lessons-2026-10.md` L10). With no IRA run started yet:

```sh
sudo systemctl start ti-data@trad-ira.service
systemctl show -p Result --value ti-data@trad-ira.service          # success
sudo journalctl -u ti-data@trad-ira.service -o cat | grep '^ti-data[ :]' | tail -n 2
#   ti-data <commit>
#   ti-data: waiting for the account's first run: /var/lib/trend-investing/engines/trad-ira/run.env is missing or empty (start the trad-ira engine once)
systemctl list-timers ti-data@trad-ira.timer                        # NEXT: the next weekday 06:15, 07:15 or 08:15 New York
/opt/trend-investing/bin/universe-rank -config /etc/trend-investing/engines/trad-ira.config </dev/null; echo $?   # 0, nothing printed
```

Once the IRA engine's run has started and its warm-up has run, the next
firing writes the day's file:

```sh
sudo systemctl start ti-data@trad-ira.service
systemctl show -p Result --value ti-data@trad-ira.service          # success
run=$(systemctl show -p InvocationID --value ti-data@trad-ira.service)   # this run only, not an earlier one
f=$(sudo journalctl _SYSTEMD_INVOCATION_ID="$run" -o cat | grep '^/var/lib' | tail -n 1); echo "$f"
#   /var/lib/trend-investing/data/streams/trad-ira/<TI_RUN>/trad-ira-<the previous session>.jsonl
sudo head -c 120 "$f"; echo                                         # {"id":"marketdata:calendar:<base>:...
sudo grep -c '"type":"market.universe.snapshot"' "$f"               # 1
sudo grep -o '"type":"market.bar.completed"' "$f" | wc -l           # 3 (IEF, SHY, SPY) plus one per holding
sudo grep -c '"type":"market.close.history"' "$f"                   # 500 on the morning after a month's last session, else 0
```

If no path is printed, this run wrote and found no file (it may only be
waiting, which also counts as success): stop there and read `sudo journalctl
-u ti-data@trad-ira.service`. Check that the date in the path is the previous
session's.

The IRA's adapter, `ti-adapter@trad-ira`, delivers that file to the engine
("Who delivers it", above). Each account's daily summary has a line for its
data job's last run: when it ended, whether it succeeded, and the newest
session in the stream file it wrote or found ([alerts and
dashboard](alerts-and-dashboard.md#the-data-jobs-line), "The data job's
line"). The dashboard has no line for the data job yet.

### A file the adapter would refuse

A file an IRA's `manifest.json` lists is never written again, so a listed
file the adapter refuses stops that account until someone helps. To prevent
that, the IRA's job reads each new file exactly as the adapter will **before**
it gives the file its name or lists it. It is the same code
(`adapter/marketdata/engine_log.py`), not a copy of the rules: the strict
read of every line, a closing price for every stock the adapter must mark,
a first session after the last file's, and no input an earlier file of the
run already names (a session retraction may repeat unchanged).

The adapter reserves `:urgent-snapshot` for the extra full snapshot and
`:urgent-snapshot:account.reconciliation` for its reconciliation.
The data job ends every stream ID with a date. If any line uses either
reserved ending, the IRA job refuses the file before listing it. For both
Boost and the IRAs, the adapter refuses the whole file before queuing
even the first part. The message gives the line number and the ending.

A stock's name can trip the same rule. The adapter names each closing mark
it adds after the stock, so a bar or close history for a stock named
`urgent-snapshot` (or ending `:urgent-snapshot`, or
`urgent-snapshot:account.reconciliation`) would give that mark a reserved
ending. The same check refuses such a line, whichever session it is in,
with the line number, the stock and the word "reserved". A person resolving
a waiting market-data input by hand cannot settle one whose ID uses either
ending either: the command refuses and changes nothing.

If the new file fails, the job fails (exit status 1, and it pages) with

`ti-data refused: Refused: the IBKR adapter would refuse <file>: <reason>. ...`

- **"It was not written or listed"** is the usual case. Nothing of the file is
  left in the folder, so the adapter never sees it. The earlier files and
  the list are as they were (a run's first try may leave a list with no files
  in it), and no recording is changed. The firing may have added that
  session's recordings, and the skipped-dividends list may already be that
  session's. The next firing
  makes the file again from the recordings and checks it again, so once the
  cause is fixed it carries on by itself; until then every firing fails and
  says so. The same recordings give the same file, so the cause is normally
  a fault in the job or a recording: keep the message and get help. Do not
  put a file in the folder by hand.
- **"It is in the run's folder but not in its manifest"**: a job stopped after
  it wrote the file and before it listed it, and the file fails the check.
  This build checks first, so expect it only from a file an earlier build
  wrote, or one put there by hand. The job never lists it, changes it or
  writes over it, and fails at every firing until the file is moved. Follow
  the IRA steps under "What happens to the file", below: step 4 moves the file
  aside (keep it: it is evidence) and runs the job, which makes it again and
  checks it.
- **"No manifest is written ... do not move it"**: a rebuild by hand
  (`--rebuild-manifest`) reads every file of the run this way, and one
  failed. Without the list, the job can't tell a leftover from a file the
  engine has already read, so leave every file where it is. Never restore a
  server snapshot for it (it rolls back both accounts); keep the message
  and bring it to the owner.

Apart from that rebuild, a file the list already holds is not read this way
again: the job checks its length and checksum, as before. What to do with one the adapter refuses is
under "No step here repairs a file the list holds", below. Boost's job does not
make this check: its refused file is moved out and written again.

### What happens to the file

The file is the engine's input for those sessions, and the Boost adapter
(`ti-adapter-boost`) carries it there. Nothing else sends it. The Traditional
IRA's adapter, `ti-adapter@trad-ira`, does the same with that account's
files: read `trad-ira` for `boost` in the folders below, `ti-data@trad-ira`
for `ti-data` and `ti-gateway@trad-ira` for `ti-gateway`. Where the two
differ, the text says so.

**When.** The adapter looks in the run's folder,
`/var/lib/trend-investing/data/streams/boost/<TI_RUN>/`, on every turn of
its loop (about once a second) while its link to IB Gateway is up and
matched. A new file is picked up within a second or two of the data job
writing it, which on a normal day is a few minutes after the 06:05 to 08:05 firing that
records the previous session.
Until 09:00 New York the file waits if the Flex reader's executions proof is
not there yet; from 09:00 the account is read without it, and a decision due
is withheld. If the adapter is not running then, it picks the file up when you
next start it. Started only after the next session has closed too, it holds
the file and waits for that session's file, so that the later session at least
can be decided; the earlier one is lost ([IBKR adapter](ibkr-adapter.md), "A
batch held for a later session's file"). If several files are waiting (the
adapter was stopped for some days), it takes them all, oldest first.

**What it sends, in order.**

1. **One account reading, as two snapshots.** Just before the file goes,
   the adapter reads the account at IBKR (positions, cash, net liquidation,
   Excess Liquidity and every open order) and asks IBKR for SPY's last
   traded price. From that one reading it sends the engine its **account
   snapshot** (positions and net liquidation, which orders are valued
   against) and then the **broker snapshot** (the same holdings, net
   liquidation, Excess Liquidity, every open order, and whether the market
   was open, by the NYSE calendar the data job uses: 9:30 to 4 p.m. New
   York, 1 p.m. on an early close).

   **As of the close, when it can stand for it** (your decision of
   2026-10-18; ADR 0019, ADR 0025 point 5, ADR 0026 point 1). The engine
   decides a session from the account at that session's close. Between the
   close and the next open the account changes only through an order still
   working, an execution, a corporate action IBKR books overnight or a cash
   posting (interest, a fee), so when the reading is taken after the close
   of the file's last session, either on that session's own New York date
   or on a later date before the next session opens with the Flex reader's
   executions proof (your decision of 2026-10-27), with no open order for the account at IBKR (working, pending or cancel-pending,
   from any client; in either read of the account and in the last list of
   open orders, read after both), no execution in the account at or since
   the close, or in the 5 minutes before it, in case the Gateway's clock is
   slow (IBKR's own list, asked for every client and read last; it
   reaches back only to midnight, which is why a reading on a later date
   needs the executions proof to cover the close to that midnight
   ([reconciliation](reconciliation.md), "The executions proof"); a
   closing-auction fill stamped at the close itself counts),
   every holding with an official close in the file, IBKR's own net
   liquidation at the read above zero, the holdings exactly the previous
   close's plus or minus the fills since, and the cash the previous close's
   adjusted by those fills, and by the deposits, withdrawals and costs the
   Flex reader has recorded, within **1% of net liquidation** (room for a
   day's interest or a dividend; `cash_drift` records the difference, and
   `unexplained_cash` that difference added up since the cash was last
   explained (for Boost, whose book states no cash, since your starting
   book), both shown in the daily summary; this check needs no client
   ID, so it catches a trade the adapter is not shown, a split or a
   transfer), and the engine holds no snapshot already stamped at or after
   that close, both snapshots are stamped **as of the close**. The previous
   close is the last account snapshot of this run, or of the earlier runs
   its approvals name, however long ago, or the **starting book** you
   stated when you approved the account's first run (or a fresh run, after
   a transfer or a sale by hand you checked; `operator approve -first-run` for the first
   run, docs/runbooks/first-paper-order.md, and `operator approve -log
   <previous run's log> ... -positions ... -cash ... -currency USD` for a
   fresh run, [operator](operator.md), "An approval"), whichever is latest: a fresh run's
   first reading is compared with the last run's close, never taken as the
   book unchecked. The
   broker snapshot records the real read time beside it (`read_at`) as
   evidence. If any of that fails, both are stamped with the real read time
   and the broker snapshot says every condition that failed
   (`not_as_of_close`). The engine then has no
   account snapshot as of the close, so it withholds any decision
   due (`stale-account-snapshot`) and orders nothing.

   **When a failed reading pages you.** Each page gives the reading's
   reason; its copy on a public relay or a GitHub issue leaves the reason
   out, since it can state cash:

   - **The joint account** decides at every session from the run's declared
     start: `decision withheld (stale-account-snapshot)`, at the first
     session withheld. Later ones withheld in a row under that title send no
     further page, even if the reading fails for a different cause. So
     silence does not mean the next reading passed.
   - **The Traditional IRA** decides only at a month's last session:
     `rebalance withheld (stale-account-snapshot)`, repeated until you
     acknowledge it. When the files read hold no month's last session,
     nothing is withheld, and the page is
     `reading after the close could not stand for the close`, urgent, at the
     first failed reading. It comes once, with no reminder: later failures
     in a row, for whatever reason, send nothing more, until a reading
     stands for the close. A reading the log marks as refused by the engine
     (from rules 1.46.0) does not end it. Only a run still open pages: once a later reading
     stands for the close, a channel that was never sent the page is not sent
     it, so a reporter reading an old log for the first time (after an
     upgrade, for example) pages nothing for a run that is over, and pages
     one that is not. So two failures can end without reaching you here. If a
     channel could not be sent the page while the run lasted, it never gets
     it, even if another channel did. And the page waits for the last
     session's close that follows the reading in the log: if that close never
     came, the failure pages only if the next reading fails too, and not at
     all if the next one stands. A failed reading never sends both pages, and a
     run of failures that began with a withheld rebalance sends no second
     one. Such a run ends at a later reading that stands for the close even
     if the log marks that reading as refused, so the next failed reading on
     a day with no decision pages again. A fresh run's first failed reading pages again. The page is the
     reporter's alone: the engine withholds and orders exactly as before.

   The daily summary of the session whose reading failed says "Cash drift:
   not checked" with the reason, from the first failure on, though the
   reading was taken the next morning.

   Two related faults page whether or not a decision is due: holdings
   (and for the Traditional IRA, cash) the engine's reconciliation cannot
   explain, and a damaged cash or
   costs ledger, which fails the Flex reader (`ti-flex@<instance>`) at its
   next weekday-morning run and pages once ([reconciliation](reconciliation.md),
   "What can go wrong"). Either can come beside the failed reading's own page.

   A batch of several files (the adapter was stopped
   for some days) is read once, after the last session's close, so only
   that last session can be decided. A decision due at an earlier one is
   withheld and paged too, even when the reading passes, because the
   reading is after that close: for the Traditional IRA, a month's last
   session followed by another in the same batch loses that month's
   rebalance.

   **One price basis: a reading as of the close is valued at the close**
   (ADR 0019, amended 2026-10-18). Each holding's mark in the broker
   snapshot is the closing price of that instrument's bar in the file's
   last session, the number the backtest marks at, and the net liquidation
   of both snapshots is the account's cash plus each holding times that
   close; IBKR's own net liquidation at the read goes beside it
   (`read_net_liquidation`), and the margin alarm compares Excess Liquidity
   (IBKR's, at the read) with that figure, never with the close's. A
   holding with no bar in the file (anything but SPY) cannot be valued at
   the close, so the reading is stamped at its read time. A reading stamped
   at its read time is IBKR's own reading throughout: IBKR's net
   liquidation, each holding marked at IBKR's last price, or with no mark
   ("mark set false") when IBKR gave none, and then the engine cannot size
   the joint account's emergency sale back to 98% from that snapshot,
   holds that sale back and asks you to act by hand.

   The account read and IBKR's last prices are one reading. The adapter first
   applies every report IBKR has already sent, so a fill or a cancellation
   received before the read reaches the engine ahead of the snapshots; it
   does not read while a fill waits for its commission; and after the
   prices it reads the account a second time. If a fill or an order report
   arrives between the start of the first read and the end of the second
   (an execution of any client's order counts, not only the engine's), if
   the holdings, open orders or cash differ between the two reads (a trade
   you placed in IBKR's own app, which IBKR reports to that app only, still
   shows there), or if any part of the account could not be read (IBKR
   timed out on the balances, say), it reads the whole account again, up
   to four reads in all; IBKR's open orders and executions, read after the
   second read, are inside the same check, so an execution arriving while
   they are read reads again too (each execution counted once, by its ID,
   so a replay of the day's list is no change). The snapshots are the
   second read, with its IBKR time.

   If the final list shows one order both open and finished (for example,
   `Submitted` and `Cancelled`, by its rows or by an order status during
   it), or its working orders differ from the second read's (side, symbol
   or quantity included), neither snapshot goes to the engine, even at the
   read time. The file waits for a fresh reading on the next turn.
   This holds even when IBKR also fails to finish its executions. An
   executions timeout alone still allows a snapshot at the read time.

   IBKR's answers for the positions and the open orders carry no request
   number, so if IBKR does not finish either list in time, or Gateway
   loses IBKR's servers part-way through (it restores them on the same
   link), a late end of it
   could be taken for the end of the next read's list on the same link:
   the adapter then drops the link instead of reading again on it, and
   takes the snapshot once the link is back and matched (`ibkr broker
   snapshot: IBKR had not ended its ...` in its log). The log line `ibkr
   broker snapshot read_at=... as_of=... cutoff: ...` names the read time,
   the stamp, the last report recorded before each snapshot and, when the
   stamp is the read time, why.
2. **The reconciliation, with every file.** From the same reading, IBKR's
   positions and cash, for the engine to compare against its book (ADR
   0025 point 5, ADR 0019). Once the engine holds a book it goes **first,
   before the two snapshots**: the engine compares IBKR's holdings with the
   book it holds and the fills recorded since, before the new snapshot
   replaces that book, so shares no fill explains are found (Degraded on
   the instrument), never quietly taken over. A run's first file, before
   which the engine holds no book, carries it behind the snapshots when the
   reading matched the previous close or your starting book (above). When
   it did not, or had nothing to be compared with, **the reconciliation goes
   alone and both snapshots are withheld**: the engine, holding no book,
   finds it unverifiable and halts, so the difference is never taken as the
   book, and the halted run's log holds no snapshot of that reading for the
   next run to be compared with. The adapter's log gives the reason. At every later
   start of the adapter, and every reconnect, the adapter sends one too,
   read once every trade IBKR replayed has its commission and its fill has
   reached the engine, and before any of the file's lines. If IBKR does not
   give the positions or the cash, what happens depends on whether an order
   is due. With one due, the adapter stops for you after three such reads in
   a row. With none due it keeps running, sends nothing, and reads again
   after 1, 5 and 15 minutes and then every 30, with the day's file waiting
   behind it; the reporter pages you, at once when a file is waiting. During
   the Gateway's nightly restart (23:40 to 01:00 New York unless the adapter's
   settings say otherwise) such a read never stops it: it waits until the
   restart is over and then reads again. This
   wait is on the server since 2026-12-16
   ([the manual's first page](README.md), "Built today and not built yet");
   an adapter without it stops after three such reads either way
   ([IBKR adapter](ibkr-adapter.md), "A reading of positions or cash that
   stays incomplete").
3. **The file, line by line, as written**: each session's SPY bar, then that
   session's close, and, between the last session's bar and its close,
   **SPY's mark** (`market.mark.recorded`): the bar's official close, which
   the engine checks a buy's price against (a buy with no mark is refused,
   `missing-mark`), with IBKR's last price beside it (`broker_last`). The
   price band compares the buy's reference price with IBKR's last price when
   there is one, and with the official close otherwise (then it always
   passes: the band has teeth only when IBKR provides a price; ADR 0026
   point 3, amended 2026-10-18), and the order records which
   (`mark_source`). Without IBKR market-data permissions on the paper login
   there is no last price, and nothing else changes: **no decision after a
   close needs IBKR market data** (an urgent margin sale during the session
   does: [IBKR adapter](ibkr-adapter.md#the-extra-full-snapshot-for-an-urgent-sale)).
   The engine therefore records the
   account snapshot before the bars, the mark before the close, and each
   session closes only after its bar, before anything for that day is
   decided (ADR 0019, ADR 0021). Each line goes with the engine's next
   input number in place of the file's own (the file format, above), and
   with the time it is sent as its "recorded" time, as every input the
   adapter sends; nothing else in it changes. ADR 0019 measures the broker
   snapshot's age at the close itself (the session's end, the time the
   engine decides at), from the snapshot's stamp, and counts a negative age
   as stale: a sale withheld or a sell refused with `stale-broker-snapshot`
   at every close means the snapshot was stamped after the close, at its
   read time, and its `not_as_of_close` says which condition failed. That
   comparison uses only the two stamps: the close's comes from the file and
   the snapshot's from IBKR's clock, so setting the server's clock never
   clears it. The server's clock matters elsewhere (each input's recorded
   time, the adapter's own timeouts); check it separately with
   `clock-check.sh` ([the server](server.md), "The clock"). A fill or a cancellation IBKR
   reports while the engine works through the file goes to the engine
   before the file's next line, so no session is decided on an account
   behind a report already received. A trade IBKR has reported but whose
   commission has not come yet holds the file's next line back until the
   fill is recorded and sent; if the commission never comes, the adapter stops
   after `commission_wait` seconds, as it always does
   ([paper trading](paper-trading.md), "What can go wrong").

Several waiting files go behind one reading, oldest first. The next day's
file gets its own.

**Exactly once.** Before anything is sent, the adapter writes every input
of the batch (the snapshots, a first file's reconciliation, every line of
the files and the mark) to a staged file beside its pending file
(`pending.json.delivered.staged`), then writes down which files it is about
to hand over (`/var/lib/trend-investing/adapters/boost/pending.json.delivered`).
It then puts the batch in its outbox a part at a time, 200 inputs to a part:
the first part at once, and each next part only when the outbox has sent
the last, counting in the `.delivered` file how many inputs have gone in. A
long warm-up (an IRA's fresh run is some 14,000 inputs) therefore costs each
input the same small amount of work as a day's file; a batch put in the
outbox whole made every input rewrite everything still unsent, which took
hours. From the outbox each input goes once, as
every other input does ([re-delivery](redelivery.md)). So:

- a file it has handed over is never sent again to its run, after a
  restart, a reconnect, or a later file;
- if it stops partway through a file, the next start carries on from the
  next line; the lines already sent are not sent again;
- it reads a staged line only when it is exactly what it wrote: a whole
  input of this batch's run, holding no number it never writes (`NaN`,
  `Infinity`), naming no input an earlier line names, and the same as any
  outbox copy under its ID. A line that fails these checks stops delivery
  with "the staged batch ... cannot be read", naming the line. Before a
  part read from disk enters the outbox, the adapter also checks every
  line for unsafe readings and conflicting snapshot IDs, including IDs
  saved by earlier builds ([the IBKR adapter](ibkr-adapter.md#how-the-balances-are-read),
  "The margin ratio"). A refusal keeps the whole part out of the outbox;
- if it stops between writing down the files and the outbox write, the next
  start finds nothing of them in the outbox or in the engine's log, takes a
  fresh snapshot and hands them over then; if it stops just after the
  outbox write, the next start finds the snapshot there and does not hand
  them over a second time;
- if it stops between putting a part in the outbox and counting it, the
  next start puts that part in again once the outbox has sent it; every input
  of it is then already in the engine's log, so each is struck off unsent
  after the adapter checks it is what the engine holds, and none is sent
  twice or skipped;
- if the engine stopped after recording an input but before answering, the
  adapter asks for that input's answer again under the same name, and the
  engine answers from its log without applying it twice;
- a batch an earlier build put in the outbox whole is taken up as it stands;
  if more than one part of it is left there, the rest moves to the staged
  file once (the log says `... moved from the outbox to its staged file`)
  and goes on in parts;
- a fresh run stops for a person if an earlier batch still has a settled
  stream input in the outbox (below). Otherwise it marks the batch dropped
  before striking the remaining entries off unsent. It also drops a batch with
  parts still staged, even if the outbox is empty. If the strike is
  interrupted, an adapter started against the earlier run's log stops
  and pages, before it writes to the outbox or the delivery record,
  while the outbox still holds entries tagged with that run; so does an
  adapter started with no streams folder, which cannot tell whose
  entries they are. Check IBKR for orders a pending input may have
  released. **Restart the fresh run once**, with its streams
  folder, to finish the strike. The engine resumes only the latest run
  (ADR 0027), so the earlier run is not resumed after the fresh run
  has started.

**When a warm-up repeats a settled input.** A bar or session close can
have the same ID in two runs. When the drain chooses a stream entry whose
ID names a settled input in `.run-ended`, it checks the envelope against
every such input. Both sides must identify the same supported market-data
kind. The adapter checks the queued
envelope's payload in the order it would send it. If the hash is missing,
invalid or wrong, the adapter stops with "outbox ... fails its payload
hash, kept unsent", even if both copies give the same hash.

Only the five [run and send fields](redelivery.md#what-it-does) may differ.
For this run's stream, including after a crash resume, the adapter strikes
an unchanged settled input off unsent only if the whole log holds exactly
one committed input under that ID and its content matches.
The engine log's record hash chain must verify on both the ID lookup and
the full read for content. A break on either read stops the adapter with
"breaks its record hash chain". A missing ID stops it with "outbox ...
settled data absent from run log, kept unsent". Two or more commits stop
it with "outbox ... settled data has multiple commits, kept unsent", even
if every copy matches. The entry stays queued and the adapter counts no
delivery for it. Earlier work in the same drain stands.
Skipping both a bar and its close could otherwise leave Boost with no
record of a missing session.

A corrected close, a change to the session's `instrument_ids` or a change
to `warm_up_start` that moves `adjusted_base` and changes adjusted closes
stops the adapter. So does an encoder change that alters the payload bytes
and therefore `payload_hash`, even when the decoded payloads are equal.
The chosen entry stays queued. Earlier work in the same drain stands.

Only one stream batch can be in the outbox at a time. Before comparing
settlements or dropping anything, the adapter checks every batch member's
ID. If the engine would read even one ID differently, the adapter stops
for a person. Before dropping an earlier batch it also checks every copy
named in `.run-ended`, including entries listed behind a settled input.

If any queued stream ID names a settled **input**, an earlier run's batch
stops the adapter with "settled data in earlier batch". Conflicting run
tags stop it with "settled data with mixed run tags". A bad copy can
give its own error first. The adapter sends and removes nothing from
the batch and leaves the outbox and `.delivered` unchanged, even on
restart. This includes a batch still marked `queuing`, one with more
parts staged and one already marked `dropped` before a strike was
interrupted. Do not restart to finish that strike.

**Recovery requires a person.** If the message says a pending input was
waiting, check IBKR's open orders, executions and order history first.
Leave the adapter stopped. Preserve the recordings, stream files, logs
and all the files named in the message. Give the developer the message
to compare the queued and settled copies with the recordings and the
engine logs. Do not edit the files or repeat `resolve --run-ended`.
Selecting the same entry again under the same conditions repeats the stop.

For "breaks its record hash chain", preserve the engine log exactly as
found. See the [durable log runbook](../runbooks/durable-log.md).

Only the developer clears these stops. Include the delivery record and
staged file with the evidence. A restart cannot settle conflicting tags,
an unsafe ID or duplicate commits.

For "settled data absent from run log", the queued copy matches the
settlement, so comparing the copies finds nothing to correct, and no
command clears the stop. It comes back on every restart of the run, and on
every later fresh run whose warm-up covers the settled session, because
that warm-up writes the same bar or close again. The settlement in
`.run-ended` is kept as evidence and must not be edited or removed
(AGENTS.md rule 6). While the adapter is stopped, nothing reaches the
account's engine. The owner decided on 2027-01-02 that a fresh run will
receive the current copy from its own warm-up. That change will replace
this interim stop. Until then, leave the adapter stopped for the developer.

**Installing this build, and rolling it back.** The first build that sends
in parts can be installed while an earlier build's batch is still being
sent. On its first step it moves everything past the batch's oldest 200
inputs out of the outbox into the staged file, in one rewrite of the
outbox; this briefly needs about five times the outbox file's size in
memory above what the adapter already holds (measured with synthetic
entries: a 362 MB peak, about 220 MB above a 144 MB baseline, for a 45 MB,
14,000-entry outbox; expect about 150 MB above the baseline for the IRA's
30 MB one). The server has 4 GB, so this is headroom, not a limit. It is a one-way door: once this build has written a
`.delivered` record with parts (`staged`), an earlier build refuses that
record at start ("the delivery record ... cannot be read") and delivers
nothing. A rollback therefore needs, with the adapter stopped: every part
of the last batch already in the outbox and sent (the log's
`outcome=delivered` line for it); the `.delivered` file copied aside as
evidence; a record without the `staged` field written in its place, an
owner's deliberate edit and the one exception to "never edit it"; and the
`.delivered.staged` file moved aside. While parts are still staged, do not
roll back: the earlier build cannot send them.

**What you see.** In the adapter's log (`journalctl -u ti-adapter-boost`):
`ibkr stream queued run=<TI_RUN> files=boost-<date>.jsonl inputs=<n>` when a
file is handed over, `ibkr stream part queued ... entries=<from>-<to> of <n>`
as each later part goes into the outbox, then one `ibkr input=... answered with ...` line per
input as the engine answers, and one `ibkr stream batch ... outcome=delivered`
line once every part is answered. In the engine's journal (`journal-query`), the
account and broker snapshots, the bar, the mark and the session close, and
whatever the engine decided at that close. Never edit the `.delivered` file; the adapter reads
it strictly and stops on anything it did not write.

**What can go wrong, and what the adapter does.** In every case below it
sends nothing from the file (or from any file after it), and stops for you
with a message naming the file. To settle a refused file of **Boost's**, leave
the adapter stopped and follow these steps in order. Boost's job keeps no list
and writes the sessions of a moved file again, but a run of it already going
listed the run's files when it started: a file moved out under it leaves the
next file it writes starting after the moved one's sessions, and the adapter,
which checks only that a file starts after the last session it delivered,
would send it, so the engine would never read those sessions. Hence the timer
is stopped and a running job waited for first, as for an IRA below. Do not
run `provision.sh` or restart the server until you have finished: either one
starts the timer again.

1. `sudo systemctl stop ti-data.timer`. Do not stop the job itself.
2. `systemctl is-active ti-data.service`. Repeat it until it says `inactive`
   or `failed`: both mean the job is not running. `activating` means it still
   is; it can take up to an hour.
3. Move the file out of the run's folder (keep it, it is evidence; never edit
   it).
4. Run the data job again (`sudo systemctl start ti-data.service`, which
   returns when the job has ended). It writes the sessions again from its
   recordings.
5. **Always:** `sudo systemctl start ti-data.timer`, and check that
   `systemctl is-active ti-data.timer` says `active`. Until it runs again,
   Boost gets no new prices.
6. Start the adapter (`sudo systemctl start ti-adapter-boost`).

**For an IRA, do not move the file yet.** Its job keeps a list of
the files it published (`manifest.json`) and never writes one again: with a
listed file gone it stops too ("... is missing: the job published it"). A run
of the job that is still going may add the file to the list only when it ends,
so stop the timer and let the job finish before you look. Leave the adapter
stopped, run nothing else of the data job by hand meanwhile, and follow these
steps in order. Do not run `provision.sh` or restart the server until you have
finished: either one starts the timer again. **Whatever you find, step 6 is not
optional: until the timer runs again, the account gets no new prices.**

The steps name the Traditional IRA's units: for another IRA, put the account's
name that the adapter's message gives (`roth-ira`, say) in place of `trad-ira`
in every command.

1. `sudo systemctl stop ti-data@trad-ira.timer`. Do not stop the job itself.
2. `systemctl is-active ti-data@trad-ira.service`. Repeat it until it says
   `inactive` or `failed`: both mean the job is not running. `activating`
   means it still is; it can take up to an hour.
3. Read `manifest.json`, in the same folder as the file, once. If it lists the
   file, or there is no `manifest.json`, leave the file where it is, go to
   step 6, and get help.
4. If it does not list the file (a copy under another name, or a file the job
   wrote just before it stopped), move the file out of the folder (keep it,
   never edit it) and run `sudo systemctl start ti-data@trad-ira.service`,
   which returns when the job has ended.
5. Check that it worked. All three must be so:
   - The command in step 4 gave no error. That alone proves nothing: the job
     also ends without an error when it only waited and wrote no file.
   - `sudo journalctl -u ti-data@trad-ira.service -n 5 --no-pager -o cat` shows
     the job's last line. It must be a file's path, starting `/var/lib/` and
     ending `.jsonl`. A line that starts `ti-data: ` instead says what the job
     is waiting for. Skip the lines after it that come from the system, such
     as `... Deactivated successfully.` and `Finished ...`.
   - `manifest.json` lists the file that path names, and that file ends at the
     refused file's session or a later one. If the refused file's name gives no
     session date, the file must end at the last session the market held before
     today.

   Then run `sudo systemctl start ti-adapter@trad-ira.service`. If any of the
   three is not so, leave the adapter stopped and get help, except in this one
   case:

   **The line says `ti-data: session <date> is not available yet`.** This is a
   wait, not a fault. From an hour after a trading day's close (17:00 New York,
   or 14:00 on an early close) the job asks for that day's prices, which the
   free plan does not serve until the next morning, and until then it writes
   nothing, not even the refused file's session. Leave the adapter stopped, do
   not run the job again, and do step 6 now. The timer runs the job at 06:15,
   07:15 and 08:15 New York, Monday to Friday (the Roth IRA's at 06:30, 07:30
   and 08:30). On the next trading day, after the first of these, check that
   `systemctl is-active ti-data@trad-ira.service` says `inactive`, then do the
   second and third checks again. If the line still says `is not available
   yet`, check again after the next run. Start the adapter only when both
   checks pass, before 09:00 New York if you can: later than that, a decision
   that was due can be withheld. If the job says `failed`, or the checks have
   not passed after the last run, leave the adapter stopped and get help.
6. **Always, at the end:** `sudo systemctl start ti-data@trad-ira.timer`, and
   check that `systemctl is-active ti-data@trad-ira.timer` says `active`. It
   may run the job at once if a firing was missed.

**No step here repairs a file the list holds.** The job checks such a file at
each firing, and refuses with "changed since it was published" if it is not as
the job wrote it. With or without that message, leave the file where it is,
leave the adapter stopped, keep every message and get help
before doing anything more. Until it is settled the account gets no new
prices and orders nothing, and over a month-end that month's rebalance can be
lost.

Do not restore the server to get the file back. A file written that morning
is normally in no snapshot yet, and a restore takes back the whole server,
both accounts: every engine then needs a fresh run you approve, and
everything recorded since the snapshot is gone ([server](server.md),
"Backups"). There are two ways out, and neither rewrites the file:

- **The exact published bytes, from a copy.** If the file was changed or lost
  after it was listed, a copy of it whose length and SHA-256 are the ones
  `manifest.json` gives can be put back in its place. It does not help when
  the file is already exactly what the list says: the adapter would refuse the
  same bytes again.
- **A fresh run of the IRA with its own warm-up**, which needs your approval.

Choose between them only with help.

- **The file is not as the data job writes it**: a line that is not JSON or
  not complete, a field missing or extra, a kind of input, version or source
  the data job does not write, a line whose contents do not match its own
  checksum (`payload_hash`), one input named twice, line numbers that are
  not 1, 2, 3, ... in order, or a last line that is not the close of the
  session the file's name gives. Something other than the data job wrote or
  changed it. Every waiting file is checked before anything is written down,
  so a refused file leaves nothing behind in the outbox.
  The reader refuses the file and names the line if any JSON object states
  a field more than once, even with a matching checksum. This applies to
  every input, including objects inside arrays such as universe rows. The
  engine treats `close`, `CLOSE` and `cloſe` (long s) as the same field.
  It also treats the Kelvin sign (`K`) as `K`. With both `close` and `CLOSE`
  in a bar's `raw` object, the adapter could mark one price while the engine
  reads another. It also refuses a field name holding a broken escape (a
  lone surrogate, which the engine reads as a replacement character):
  "line <n> has a field name '<name>' that is not valid UTF-8 text". And it
  refuses a field name holding a character the adapter's Python does not
  know (unassigned, or a noncharacter such as U+FFFE or U+FDD0 to U+FDEF):
  "line <n> has a field name '<name>' holding a character this reader's
  Unicode tables do not know". Either way the engine could match the name
  onto another field. The name is shown in Python's quoted form, with such
  a character written as an escape (`'close\ufffe'`, say). Keep the file
  unchanged and ask the developer.
  A different refusal is "line <n> closes session <date>, which is not after the
  session <date> an earlier line closes". The file's session closes go back
  or close one session twice: the data job wrote it wrongly or someone
  edited it. Keep the file as it is (it is evidence) and ask the developer;
  the IRA's job refuses such a new file before it lists it ("A file the
  adapter would refuse", above). A gap between closes is not refused by this
  check.
  Another: "line <n> closes session <date> at <time>, which is not that
  session's NYSE close <time>", "line <n> closes session <date> with event
  time <time>, which is not its period_end <time> (ADR 0021)", "line <n>
  closes session <date>, which is not an NYSE trading day", "line <n>
  closes session <date>, in a year the NYSE calendar does not cover", "line
  <n> closes session <date> with event time <time>, which cannot be read as
  an instant", "line <n> closes a session with no period_end that can be
  read", or "line <n> closes a session with a payload that does not carry
  exactly the fields instrument_ids, period_end". Every session close must
  sit exactly at its New York session's close by the NYSE calendar the data
  job uses (4 p.m. New York, 1 p.m. on an early close), its event time must
  be that same instant, and its payload must carry just those two fields,
  spelled exactly (the engine does not tell `period_end` from `PERIOD_END`,
  and would read the last one). The engine reads a close's session from its
  UTC date. A close at the NYSE close always falls on the same date in New
  York and in UTC, but a close at an arbitrary time need not: a close at
  8 p.m. New York, say, is the next day in UTC, so the engine could read two
  sessions as one. The data job writes every close at the NYSE close, so the
  file was written wrongly or edited: keep it as it is and ask the
  developer, as above. The calendar-year message
  also comes when the calendar has not yet been extended to a new year
  (`adapter/marketdata/nyse_calendar.py` covers 2022 to 2030); that needs a
  new build.
- **Two waiting files overlap**: a second file for the same session (a copy
  under another name, say), a file whose first session is not after the
  last session of the file before it, or two files naming the same input.
  One input may repeat: a momentum stream's calendar reaches back to the
  run's start, so every file writes each recorded session retraction
  (`market.session.retracted`) again under the same name. A repeat with the
  same contents is sent once; one whose contents differ is refused.
  The message names the later file; settle it by its account's steps above
  (once it is moved out, the earlier one is delivered).
- **The file is not this run's** ("it is not this run's"): it carries
  another run's name, configuration hash or build than the engine now
  running. A file copied from another run's folder, or a run restarted under
  another configuration or build without a fresh `TI_RUN`.
- **A file older than one already delivered** appears: the sessions would go
  to the engine out of order. A file put back by hand, or a clock problem.
- **The run's folder does not exist** when the adapter starts: the warm-up
  has not been written for this `TI_RUN`. The adapter refuses to start and
  names the warm-up command. Run the warm-up ("The one-time warm-up",
  above), then start the adapter.
- **The run's stream folder cannot be found or told apart** (the message
  begins "the run's stream folder is found by the run's identity, from its
  durable log", and says the log cannot be read or that no earlier folder is
  a whole copy of this run's history): the adapter stops and delivers
  nothing, since a wrong folder could feed the engine another run's days.
  Check the engine's log is whole and readable, then move the unmatched
  folder aside as the message says and start the adapter again.
- **The kept bases file does not read** (`pending.json.basis`): nothing
  stops and nothing is logged. The adapter never reads the file: every start
  and reading walks the earlier runs again, and a walk for both historical
  bases overwrites it. An earlier run's log that cannot be read, or whose record
  hash chain is broken, does stop it, naming the log. Keep that log exactly
  as it is, stop every data timer and bring it to the owner, as the data
  job's own refusal of a damaged log says ("A crash resume", above); never
  restore a server snapshot for it, since the only backup is the whole
  server and restoring it rolls back both accounts ([server](server.md),
  "Backups"). If the adapter's message still says to restore the log from
  the backup, do not follow that part.
- **The `.delivered` file cannot be read.** This includes a field stated
  twice in the same object, such as two values for a batch's `state`.
  Every run stops before delivering anything while the record is unreadable.
  Leave the adapter stopped and keep all the files intact. Check IBKR's
  open orders, executions and order history for orders a pending input
  may have released. Ask the owner or developer for help. Never edit the
  record or restore a server snapshot for it. Restoring the snapshot
  rolls back both accounts ([server](server.md), "Backups").
- **The adapter cannot verify a stream input's run.** Every stream envelope
  in the outbox must carry the run name in `correlation_id`, spelled
  exactly that way. It must be one folder name on the server, between
  1 and 255 UTF-8 bytes, with no slash or NUL and neither `.` nor `..`.
  An adapter input's `run` tag in the outbox, when it has one, must be a
  valid folder name too. A pending input that states `correlation_id`
  must state it once, spelled exactly that way, as a valid folder name,
  whether or not its outbox copy is still there. The adapter treats a
  pending input as a stream input if it states `correlation_id` in any
  spelling, states no `source`, or states a source other than `ibkr`.
  A pending input that states `source` more than once, or spells it any
  other way than `source` (for example `Source`), stops the adapter:
  the adapter cannot tell which copy is meant. A pending stream input
  and its outbox copy under the same ID must both carry the tag and name
  the same run. A missing, misspelled, repeated, invalid or conflicting
  tag stops the adapter before it changes the files or replays a pending
  input, at startup and at every turn while running, even without a
  streams folder.
  Ordinary inputs the adapter creates outside a batch need no run tag.
  For example, a session close from `ibkr` can replay on restart or on
  the next turn when both copies are untagged.
  Check IBKR for orders a pending input may have released. Leave the
  adapter stopped, keep the files intact and ask the developer.
- **The staged batch cannot be read** ("the staged batch ... cannot be
  read"): the `.delivered.staged` file is missing, or is not the one the
  `.delivered` file names (its checksum or length differ). At startup the
  adapter checks this run's whole unfinished staged file before sending
  anything, even a part already in the outbox. Check IBKR first for any
  orders named in the stop. Leave the adapter stopped and involve the
  developer to restore both files together from backup. Never edit either.
- **Saved inputs refused at start**: at startup, before it
  resumes a batch or asks for a pending input again, the adapter holds every
  saved input's own field names and its envelope's, whatever its type, and
  the nested fields of every saved bar, session close and other data-job
  input, to the same field-name
  rule as a stream line (above: no field stated twice, whether spelled
  exactly alike, written with an escape such as `\u0063lose`, or matched
  only by the engine's case-insensitive match; no broken escape; no
  character too new for its Python). It reads every field each input
  states, so an exact repeat is refused too, and it reads the input's type
  as the engine does, whatever its case (`TYPE` is the type; a pending
  input that states its type only in another case is stopped first by the
  margin check, as one that cannot be classified: [the IBKR
  adapter](ibkr-adapter.md), "The margin ratio"). It checks the
  pending input, every outbox entry and every line of the staged file this
  run could resume. Each saved session close in them is also held to the
  close rule a stream line is held to (above, "What happens to the file";
  a pending input is judged on its own type and payload, whatever else it
  carries, and an outbox or staged entry on its envelope, or on its own
  fields when it has none):
  schema version exactly 1, an event time that is a time with its zone, a
  payload of exactly `period_end` and `instrument_ids`, its `period_end`
  its session's NYSE close (early closes included) with its event time the
  same instant (ADR 0021), and its instrument IDs a non-empty, strictly
  ascending list. A close the engine already committed is refused too. Each
  line of the stop gives the rule it breaks. The data job never writes such
  an input, so a refusal means an earlier build or a hand edit saved it. The
  stop names each location, the input and the field or the close's fault,
  each name (an instrument ID a close's fault quotes included) shown as
  the margin stops
  show an ID (quoted, account numbers masked, control characters escaped,
  cut to 64 characters), and nothing is resumed, rewritten or sent. With a
  pending file there, its last line, the one a failed-unit page shows, says
  the pending input may already have released orders, before the list of
  files not to edit. Check IBKR first for any orders a pending input may
  have released. Leave the adapter stopped, keep every file it names
  unchanged and ask the developer.
- **The link to IB Gateway drops while the snapshot is read**: nothing is
  written down or sent. Once the link is back and matched, the adapter takes
  a fresh snapshot and hands the file over then.
- **The reading cannot stand for the close**: it was read before the
  close, or read on a later New York date than the close without the Flex reader's executions proof reaching the midnight that starts the reading's day (no proof, one set aside, or a statement ending too early), with an execution at or after the close in that proof, a fill journalled at or after the close, or read at or after the next session's open ([reconciliation](reconciliation.md), "The executions proof"); IBKR shows an open order for the account from any
  client (working, pending or cancel-pending); IBKR's executions could not
  be read in full, or one is at or since the close; a holding has no
  official close in the file; IBKR's own net liquidation is not above zero;
  the holdings are not the previous close's plus or minus the fills
  recorded since; the cash is more than 1% of the net liquidation at the
  close (IBKR's own at the read when the account cannot be valued at the
  close) from the previous close's adjusted by those fills and by the
  deposits, withdrawals and costs the Flex reader has recorded, or that
  record cannot be read; or the engine
  already holds a snapshot as of this close or later (the conditions
  above). This stops nothing, except for a run's first reading that is not
  the book it was compared with: that one sends no snapshot, only its
  reconciliation, and the account **halts** as unverifiable; the remedy is
  a fresh run whose approval states the book you read in IBKR
  ([reconciliation](reconciliation.md), "What can go wrong"). Otherwise
  the file goes, with both snapshots stamped at the read time and the
  reason in the broker snapshot (`not_as_of_close`); the engine withholds
  any decision due (`stale-account-snapshot`), and you are paged as
  "When a failed reading pages you", above, says.
- **IBKR cannot give the whole account in four reads**, with waits of 5, 15
  and 30 seconds between them (the message
  begins "the account could not be read in full for the broker snapshot"
  and names what could not be read): nothing is written down or sent, and
  the adapter stops, since a snapshot missing a figure would hold back the
  sale back to 98% for nothing. Check IB Gateway's link (`journalctl -u
  ti-gateway`), and that the account holds only whole US-dollar shares and
  reports its balances in US dollars, then start the adapter again; the
  file is delivered then. This is not one of the refused-file cases: leave
  the file where it is.
- **The adapter was not running when the file was written** and starts
  later that morning: it delivers the file then, behind a reading that
  stands for the close only with the executions proof and only before the
  next open. Started from 09:30 until that day's close the session is
  withheld; started after that close the file is held for the next one
  ("When", above). If an unsent order simply missed its session, the
  relay retires it automatically and goes on. See
  [expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal).
  Keep the adapter running on a paper day.
- **A fresh run with the old run's file still in the outbox.** If you start
  a new `TI_RUN` before the adapter finishes sending the old file, the
  fresh run's own warm-up carries the whole history again. If the outbox
  holds a settled stream input in the old batch, leave the adapter stopped
  for the developer (see “When a warm-up repeats a settled input” above).
  Otherwise the adapter first marks the old batch "dropped" in
  `.delivered`, just as it does for an old batch that never reached the
  outbox. It then strikes the remaining
  entries off the outbox unsent in one write, so a stop partway never
  leaves the lines without their snapshot.

  A stop between those writes leaves a valid delivery record marking the
  batch dropped and entries tagged with the old run still in the outbox.
  If the journal says `still queued` with `outbox lock refused`, leave
  the adapter stopped and have the developer investigate the
  [lock failure](redelivery.md#who-runs-the-commands) before any restart.
  An adapter started against the old log or without a streams folder
  stops and pages with `DeliveryRecordInvalid` before it reconciles,
  replays a pending input, sends, strikes or stages anything.

  First check IBKR for orders a pending input may have released.
  **Restart the fresh run once** only for this interrupted strike. Use
  the run that marked the batch dropped, with its streams folder, to
  finish the strike. Leave the outbox, delivery record, staged file and
  pending input intact.

  The old run cannot be [resumed](../runbooks/durable-log.md#resume-after-a-crash)
  once the fresh run has started: the engine resumes only the latest log
  in its folder (ADR 0027). Its dropped files are handed over again, behind
  a fresh snapshot and skipping each line its engine already recorded,
  only to a resume the engine accepts.
- **More than one stream folder of one run** (a warm-up run for a resumed
  `TI_RUN` while the first run's log was missing, then the log restored,
  say: "A crash resume", above): the adapter refuses to start, naming both
  folders, and sends nothing. Move the folder that should not
  be there out of `streams/boost/`, keep it, and start the adapter again.
- **A run that only shares the identity of the run whose folder it finds**
  ("nothing shows it is that run's crash resume": a dry-run first run
  started again without an approval, a resume of a first run that committed
  only its configuration, or a log that is not a copy of that run's
  records: "A crash resume", above): the adapter refuses to start, naming
  both logs, and sends nothing. For the first two, start a fresh run with
  its own warm-up (a dry run needs no approval; a paper run needs its
  approval); for the third, resume the crashed run's
  own log with `engine -resume`.
- **A log beside a stream folder that cannot be read**: one whose first
  records cannot be read cannot be matched to any run. The adapter warns,
  naming its folder, and refuses to start ("cannot be matched to any run"),
  whether or not a folder of the running run's own name exists. After a
  crash resume, keep the logs and folders exactly as they are, stop every
  data timer and bring it to the owner, who finds the first run's log as
  the engine wrote it; for an old run's log, once its run has ended, the
  owner (not the operator) moves the folder out of `streams/boost/` and its
  log out of the engine's log folder, keeping both as evidence in a folder
  outside both. One whose first
  records name this run but whose later records cannot be read stops the
  adapter ("names this run in its first records but cannot be read"), and
  one whose stated record hashes are not the ones its records give stops it
  too ("does not follow its record hash chain"): keep that log exactly as it
  is, stop every data timer and bring it to the owner. The market-data jobs
  refuse the same logs, and for the unmatched log the adapter's message
  gives this same remedy ("A crash resume", above); its messages for the
  other two cases may still say to restore the log from the backup. Never
  restore a server snapshot for any of these logs: the only backup is the
  whole server, and restoring it rolls back both accounts
  ([server](server.md), "Backups"). If the adapter's message says to restore
  a log from the backup, do not follow that part; stop for the owner as this
  chapter says.

The adapter reads each staged line strictly. A line that states one field twice, states a number whose digits are not all zero but which reads as zero (`1e-400`), or holds an envelope with two field names that differ only in case stops delivery at that line, naming it, before anything of it is queued. Such a stop is raised at the line, so a damaged file may stop with the line's reason and not the digest check's.

## Dividend currencies

The momentum data job fetches the ECB's [full history of euro reference
rates](https://www.ecb.europa.eu/stats/eurofxref/eurofxref-hist.zip) and extracts
the CSV with Python's standard library. Each successful validated fetch writes
one immutable file named `fx-ecb_<UTC-fetch-date>_<YYYYMMDDTHHMMSSZ>.json`.
Its session is the UTC fetch date, and its body contains every downloaded
fixing newer than the coverage boundary K before that fetch, plus source,
URL, `fetched_at` and `covered_before`, the K computed from the recordings
present before writing. The first fetch bootstraps all history and stores
`covered_before` as null. A fetch with
no new fixings still records an empty CSV body, preserving coverage.
The whole fetch is installed atomically through the recording writer, so a
crash exposes either all of its fixings and coverage or none of them.
On load, recordings are ordered by `fetched_at`. The first must be the
bootstrap, and every later `covered_before` must equal K from the preceding
recordings. A deleted or moved predecessor refuses with "ECB recording chain
is broken at <name>".

K is the maximum across recordings of each recording's newest fixing date
and its `fetched_at` UTC date minus one day. A fixing already recorded must
match exactly, including which currencies are available. A difference refuses
with "ECB revised the <date> fixing". A downloaded history omitting any
recorded fixing refuses with "ECB history no longer contains the <date>
fixing". An unrecorded fixing dated on or before K refuses with "ECB published
a <date> fixing after <date> was treated as complete". These checks run before
writing and again against the reloaded union after writing. Under the FX lock,
a fetch whose `fetched_at` is not later than the latest recorded `fetched_at`
fails with "system clock is behind the latest ECB recording": it warns, writes
nothing and continues with existing recordings. Every fixing must be
dated no later than its recording's UTC fetch date, checked on write and read.
Concurrent FX fetches across momentum instances are serialized by an exclusive
`flock` on `<data>/.fx.lock`, held from reading the predecessor and coverage
through downloading, writing and rechecking the union. A waiting fetch reloads
the predecessor and coverage after acquiring the lock. It polls for up to five
minutes, then refuses with "another job is recording ECB rates". Closing the
file releases the lock, including when a job exits or fails. The data directory
must already exist; the lock never creates it and refuses with "no data directory"
when it is absent. Production supplies this directory.
See "What can go wrong" below for the historical-revision recovery procedure.

Encoding reads the union of all FX recordings, rejects conflicting duplicate
dates. Coverage includes the newest fixing date in that union and each
recording's UTC fetch date minus one day, including dates after the stream's
last session. Conversion uses only the dividend's prior window. FX recordings do not enter the split/dividend manifest that triggers published-file rechecks.
Rechecking an older session cannot add a backdated action-manifest change.
The body read has a 120-second monotonic deadline and a 20 MB byte cap.
The connection uses a 60-second per-operation socket timeout; the data unit
is bounded by `TimeoutStartSec=1h`. The CSV's declared and actual uncompressed size are capped at 50 MB. Sector labels
are recorded before the ECB request so an ECB outage preserves that day's
labels. A network, HTTP, size or deadline failure, an invalid ZIP response, or a
malformed downloaded CSV, stale archive or incomplete archive warns and continues with existing recordings, writing
nothing. Well-formed revised, withdrawn or backdated histories refuse. Missing required conversion input refuses publication. These information
rates adjust historical prices for ranking and never price an order.

A dividend paid in currency X becomes dollars as cash × (USD per EUR) /
(X per EUR), using the latest usable fixing dated strictly before the ex-dividend
date, from ex-date − 1 through ex-date − 5 calendar days. The ex-date's own
fixing is never used: the factor's P is the prior session's close. EUR needs
only USD per EUR; USD passes through unchanged and needs no rate recording.

Let K be the later of the newest recorded fixing date and every recording's
UTC fetch date minus one day. An archive fetched on UTC day F is complete
only when its newest fixing reaches at least the last TARGET business day on
or before F − 1. TARGET closes on weekends, 1 January, Good Friday, Easter
Monday, 1 May, and 25 and 26 December. Good Friday and Easter Monday use
computed Western Easter. An archive ending earlier is stale, warns and writes
nothing, and grants no coverage. Each accepted archive must also contain a
fixing row with a USD rate for every TARGET business day from
max(previous K + 1, 2024-01-01) through its newest fixing. Bootstrap checks
start on 2024-01-01. A missing row or USD rate makes the download incomplete,
warns and writes nothing. The shared continuity and conversion floor is
2024-01-01. A non-USD dividend whose conversion window starts before this
floor (ex-date − 5 < 2024-01-01) refuses with MissingData:
"dividend conversion before 2024-01-01 is not supported: <ex-date>".
IRA streams read no dates before 2025, so normal operation never reaches this
floor.
If K < ex-date − 1, the window is incomplete and publication
refuses with MissingData. A later firing retries, even if an older usable
fixing exists or the currency is uncovered. Once K ≥ ex-date − 1, an uncovered
currency or a window with no usable fixing skips that dividend's adjustment.
Recorded fixings are immutable and new fixing dates must be after the
previously persisted coverage boundary K. A missing or malformed currency is unavailable without
loading FX and follows the same skip handling. Encoding loads FX only for a
valid non-USD dividend within the ticker's adjustment window and after its
first close. Exclusions name the ticker, ex-date and reason. A currency
code appears only if it consists of three uppercase ASCII letters. For a
missing or malformed code, the skip record stores `null` in `currency`.
The original action stays in the recording.

The data job writes each skipped dividend to `skipped-dividends.jsonl` in
the instance's streams folder. Each version 1 JSON line holds the ticker,
ex-date, currency, reason and session of the stream that found it. A
ticker that is not a plain ticker is stored as `[nonstandard ticker]`. Each
firing replaces the list or removes it if no dividend was skipped. The
dashboard shows this list (alerts-and-dashboard.md, "Dividends skipped for
want of an exchange rate"). For a universe member, the
first trading session on or after that ex-date is omitted from its history,
so a ranking cannot span the unadjusted jump. Required and held instruments
retain the existing fail-closed refusal when an adjustment is unavailable.
For an unavailable-conversion skip, other valid dividends on the same ex-date
are still applied. A converted amount at or below zero, at or above the prior
close (restated onto the ex-date share basis), or not finite refuses a required
or held instrument. For a universe member, invalid converted cash removes that
date's actions and excludes one session, including any other dividends on that
date.

## Checking recordings before an upgrade

The bar checks under [Recording](#recording) (the raw `adjusted` flag, each
bar's New York date, the file's kind and session) apply to recordings
already on the server, not only to new ones. So do two checks on the file
whose bars a job takes (the day's `grouped_` file, or its `universe_` file
on a day without one): its fetch time must be in the one shape the job
writes, `YYYY-MM-DDTHH:MM:SSZ` (an earlier build also took unpadded fields
or a lower-case `z`), and no bar row may have a missing, blank (empty or
only white space; an earlier build took white space) or repeated ticker.
Every row's ticker is checked before a job picks out the stocks it uses,
so one bad row stops the whole session even for a stock neither job reads.
Boost's and the IRA's jobs read their bar recordings from the base at every
firing, so one historical file that fails stops both jobs at the first
firing after the install. A recorded retraction's fetch time is checked
the same way whenever the retractions are loaded, and the program refuses
to write a retraction (`marketdata retract`) whose fetch time would fail. The
IRA's job alone also refuses a universe file whose reference rows are
malformed or list one ticker with two reference types (Boost reads no
universe rows). It checks those rows only for the sessions of a file it is
encoding, not from the base: the new file it is publishing, and a published
file it checks again (the one requested, one a changed split or dividend
recording reaches, or one manifest recovery takes in). Such a universe file
stops a firing that encodes its session from a file that includes that
session's universe snapshot. A published file that went out without a
session's snapshot is checked again without it (manifest recovery reads the
same omission from the stream itself), so a universe recording made for
that session later, by another instance, is not read when that file is
encoded again. A file published after that recording exists does read it,
since it is encoded from the base: its bar checks above, and its agreement
with the day's `grouped_` file, stop that firing if they fail; its
reference rows are not checked, because that session is not one of the
later file's own. The command below checks it in full. Before installing the first build with these checks, and before a later build that
tightens them, check the recordings with the new build's own command, on the
server, as the job's user, pointing `PYTHONPATH` at the new build's
`ti-data` file (copied to the server, not yet installed over
`/opt/trend-investing/bin/ti-data`). It only reads; it writes and moves
nothing:

```
sudo -u ti-trader env PYTHONPATH=<path of the new ti-data file> \
  python3 -m marketdata verify --out /var/lib/trend-investing/data \
  --first <earliest base> --asof <last recorded session>
```

`<earliest base>` is the earlier of the two runs' bases. Boost's base is its
configuration's `warm_up_start`. The IRA's configuration has none: its base
is the first session of the calendar in its run's first stream file, the
date its warm-up was given as `--backfill-from` (the first line of the
oldest
`/var/lib/trend-investing/data/streams/trad-ira/<TI_RUN>/trad-ira-<YYYY-MM-DD>.jsonl`
is the calendar, and its first session is the base. Use the first `TI_RUN`
in a chain of crash resumes here. See "A job for the IRAs").
Give `--asof` the last session both jobs have recorded, since a session not
yet recorded is reported as missing.

The command reads every grouped and universe recording named for a day in
that span and checks its digest, its kind and session against its name, the
raw `adjusted` flag, each bar's New York date, its fetch time (in the one
shape the job writes, `YYYY-MM-DDTHH:MM:SSZ`, as the stream reader takes
it) and that no bar row has a missing, blank (empty or only white space) or
repeated ticker, that each universe file's reference rows are well formed
and list no ticker with two reference types, and that a day's two files
agree. It does not check that a universe file lists at least one reference
ticker, which the IRA's job requires of a session it encodes. It names each
NYSE session with neither file and no recorded retraction, so an empty or
wrong folder fails.

For grouped files the command checks the same layout, ordering, size and
nesting limits as backfill, reuse in a universe, and replay by both engines.
Repeated fields are refused even if the digest matches the last value.

It reports each failing bar file and the first failure of each independent
check. For example, it reports the first repeated ticker and can still
report a bad fetch time and a disagreement between the two files. It goes
no further in a file it cannot read, whose bars are not a list of rows,
or whose grouped bars were discarded after a timestamp error.
In `N recordings checked, M failed`, M counts messages, so it can exceed N.
It does not check bar values, splits, dividends, sectors or the written streams.

If you see `the retractions cannot be read`, the command stopped reading
retractions at the first failure and counted none of them. Even a correctly
cancelled day without bars then shows as `no recording for trading day <date>`.
Check the retraction failure first. See
[A recorded retraction with a bad fetch time](#a-recorded-retraction-with-a-bad-fetch-time).

On exit 1, hold the install. For a bad grouped file, use the procedure
below with the new build's path and run the check again. Bring any other
failures to the orchestrator.

## Re-fetching one grouped file

Use this when a bar check identifies a bad `grouped_YYYY-MM-DD.json`
for a day no run has published yet: a morning firing, or a first warm-up,
refused on it, so no stream file holds the day. A day any run has already
published is refused (see "A day a run already published", below).
If two files disagree and you cannot tell which is wrong, keep both in
place and investigate first. Installing this command requires only a
`ti-data` update. The adapter and engine can keep running for the install.

**Decision of 2026-12-23.** Leave a bad past-day `universe_` file in
place and stop for a person. Today's reference tickers could be recorded
as that day's listing, changing the shared input the engines read
([ADR 0026, section 8](../adr/0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md)).
`--refetch-kind universe` therefore fails without a request or a write.
Recover the original listing from evidence.

1. Stop every data timer (`ti-data.timer` and each `ti-data@*.timer`) and
   let running jobs finish. Keep every data job idle through step 2. Allow no starts by hand, warm-ups or retractions meanwhile.
   There is no lock between the last check and the install. If you cannot
   keep the jobs idle, stop for a person.

   Set `D` to the date in the refusal. **Before quarantine**, check the
   dates of all `grouped_*.json` and `universe_*.json` in the data folder.
   If any is later than `D`, or you cannot tell, leave the file where it
   is and stop for a person. Ordinary backfill does not make this check.
   Boost can fetch a missing grouped file in its backfill even if a universe
   survives. The IRA can fetch it if both are missing.

   Move only the bad grouped file, unchanged, into a new
   quarantine folder so earlier evidence stays intact. If the file is
   already in quarantine, set just `D` and `data`.

   ```sh
   D=2026-03-10
   data=/var/lib/trend-investing/data
   sudo -u ti-trader mkdir -p "$data/quarantine" &&
     saved=$(sudo -u ti-trader mktemp -d "$data/quarantine/$D.XXXXXXXX") &&
     sudo -u ti-trader mv "$data/grouped_$D.json" "$saved/"
   ```

2. With the secrets unlocked, run this in the same shell. The transient
   unit gets the same data-only credential as the timer jobs. The command
   reads the `MASSIVE_API_KEY=` line from systemd's `secrets` file.

   ```sh
   sudo systemd-run --wait --pipe --collect -p User=ti-trader -p Group=ti-trader \
     -p UMask=0027 -p LoadCredential=secrets:/run/trend-investing/secrets/units/data.env \
     -p NoNewPrivileges=true -p PrivateTmp=true -p ProtectSystem=strict -p ProtectHome=true \
     -p ReadWritePaths=/var/lib/trend-investing/data \
     -p ReadOnlyPaths=/var/lib/trend-investing/engines/boost \
     -p "InaccessiblePaths=-/var/lib/trend-investing/engines/boost/operator -/var/lib/trend-investing/engines/trad-ira/operator -/var/lib/trend-investing/engines/roth-ira/operator" \
     -p ProtectKernelTunables=true -p ProtectControlGroups=true -p RestrictSUIDSGID=true \
     /opt/trend-investing/bin/ti-data --data "$data" --refetch "$D"
   ```

   The properties after the credential are the ones `ti-data.service`
   sets: the command can write only the recordings folder, and the
   operator inboxes are hidden from it, as from the timer job.

   It requests only that day's unadjusted bars. The date must be an
   unretracted NYSE session before today in New York and the grouped file
   must be absent. A retraction counts whatever its file is called: the
   command reads every `retraction_*.json` by the session it records, as
   replay does. No run may have published the day: the command always
   reads every run's stream folder under `$data/streams` (the files' names
   and any manifest; `--streams` is refused with `--refetch`) and refuses a
   day on or before the newest session any run's files reach, because that
   run's engine may already have read the day's bars. It refuses too when
   `$data/streams` is missing, when a stream folder or manifest cannot be
   read, when a manifest entry's span or last session disagrees with the
   session in its file name, when any `grouped_` or `universe_` recording
   in `$data` is for a session later than `D` or has a name that gives no
   session, when `retraction_D.json` is present (whatever session it
   records), and when any `retraction_*.json` in `$data` (whatever its name)
   retracts `D` (the case this serves is a bad recording
   of the newest session, so a later one means a run may have gone past the
   day even if its stream file is gone). These checks, the retraction, the
   published streams and the later recordings, are made before the request
   and again just before the file is installed. The [recording checks](#recording) apply to every bar,
   including agreement with any surviving universe bars. A refusal exits
   non-zero and leaves the recordings unchanged. Keep the quarantined file
   and both jobs stopped until resolved. For a bad Massive answer, run the
   re-fetch again later. If it says
   `the grouped and universe recordings of <date> hold different bars`,
   the new answer disagrees with the surviving universe. Keep that file
   too and stop for a person.
   Two failures are different, because the new grouped file is already in
   place. If the output reports `NotDurable` (the file is recorded but its
   folder could not be synced), keep it, never quarantine it, and run the
   command again only after the folder's disk is healthy: the retry then
   refuses because the file exists, which is expected. If it reports
   `NotCleanedUp` (the file is recorded and synced, but its temporary
   `.part` file could not be removed), keep the new file, never quarantine
   it, and do not re-fetch again: fix the fault, delete only the `.part`
   file the message names, and go on. In both cases go on to step 3.
   Success prints the new path. No stream is written by this command.

3. Only after the grouped file is safely installed, restart the timers
   you stopped. If that weekday's last timer firing has already run
   (08:05 New York for Boost, 08:15 for the IRA), start the job by hand
   (`sudo systemctl start ti-data.service` or `ti-data@trad-ira.service`),
   or the day's stream waits for the next weekday. If the first warm-up had
   failed, repeat that warm-up.

**A day a run already published, a missing streams folder, or a later
recording.** The command writes nothing if you see any of these messages.

- "is already published to a run" names the stream file or manifest that reaches the day.
- "does not exist" refers to `$data/streams`.
- "records a session later than" names a later grouped or universe recording.
- "is not a grouped or universe recording of this job's naming" means the
  job cannot determine the session from the file name.
- "not that file's name or a span" means a manifest entry contradicts its
  file name or lists a first session later than its last.

Keep the quarantined file, the run's files and its manifest unchanged.
Stop for a person and bring the refusal to the owner. A run's engine may
already have read the day's bars. Changing even the fetch time would
change its history (ADR 0027).

Both accounts share `$data/streams`. The other account may already have
published there, and Momentum creates `$data/streams/<instance>` for its
lock before publishing. A failed first warm-up can therefore leave
`$data/streams` present. If it is missing, ask the orchestrator or the
owner to check where the runs' streams are.

The owner's path for a published day is a fresh run with its own warm-up
([start a fresh run after an earlier one](../runbooks/durable-log.md#start-a-fresh-run-after-an-earlier-one);
"A file already written differs", under [The daily data job](#the-daily-data-job)).
Never restore the server snapshot ([server](server.md#backups)) to repair
one recording: it rolls back both accounts' durable state, so every engine
then needs a fresh run anyway, and anything recorded since is lost. The
re-fetch stays refused while the earlier run's stream folder is under
`$data/streams`, so leave every folder where it is.

## Restoring ECB recordings

If a run's file "needs ECB conversion input", check for missing recordings
before considering a fresh run. A firing that finds no ECB recordings
and then downloads and writes a fresh ECB recording starts a new chain
(a firing whose ECB fetch fails writes none, so restoring is still
possible). Restoring the old files alongside it then gives
"ECB recording chain is broken".

1. **Stop every data timer.** List them with
   `systemctl list-timers --all 'ti-data*.timer'`. For `ti-data.timer` and
   each active `ti-data@*.timer`, note the name and run
   `sudo systemctl stop NAME`. Let running jobs finish: for each matching
   service, wait until `systemctl is-active` no longer says `active` or
   `activating`, and check that no warm-up or run by hand is still going:
   `systemctl list-units --state=active,activating 'ti-data*' 'ti-warmup*'
   'run-u*'` lists none, and `pgrep -af bin/ti-data` shows no data process (a
   warm-up such as `ti-warmup-ira` runs for hours and can write a new ECB
   recording). Allow no starts by hand or
   warm-ups during the repair. `stop` leaves the timers enabled, so do not
   reboot the server or run `provision.sh` (which enables and starts them)
   until the repair is done. If either happens, check the timers, running
   jobs and any newly written ECB recording again before continuing.
   While recovery is uncertain, keep every data timer stopped.
2. Preserve every recording, including any damaged file. Restore missing
   or damaged files only from a separate, unchanged copy of the recording
   files. Never roll the server back to a [snapshot](server.md#backups)
   for this. If there is no such copy, or a later firing has already
   written a new ECB recording since the loss, leave the files alone,
   keep the data timers stopped and stop for a person.
3. **Verify the restored chain offline.** Compare the restored files byte
   for byte with the separate copy, and check that the complete set of
   `fx-ecb_*.json` file names in `$data` is exactly the set in the copy
   before the loss, each file byte-identical. A chain missing its tail, or
   missing an intermediate recording that added no coverage, can still
   load, so the loader alone proves neither. From `adapter/` in the
   matching checkout, run this on a copy of every `fx-ecb_*.json` file
   that will be in `$data` afterwards (the surviving files and the
   restored ones together), using their directory
   in place of `DIR`. It checks the chain described in
   [Dividend currencies](#dividend-currencies) without fetching or writing.

   ```sh
   python3 -c 'import sys; from marketdata import fx; print(fx.load(sys.argv[1]).fetched_at)' DIR
   ```

   Check the printed UTC fetch time against the last known recording.
   If any check fails or you cannot confirm completeness, keep every
   data timer stopped and stop for a person.
4. **Only after verification, restart every data timer you stopped.**
   For each name, run `sudo systemctl start NAME`, check that
   `systemctl is-active NAME` says `active` and confirm the next firing
   with `systemctl list-timers NAME`. A stopped timer sends no failure page.
   If a firing has passed, check the corresponding service's journal.
   The timer may already have caught up on restart. If it hasn't, start
   that job now (`sudo systemctl start ti-data.service` for Boost or
   `sudo systemctl start ti-data@trad-ira.service` for the Traditional IRA,
   substituting the instance name for each other IRA). Check the journal
   and confirm the expected session's file for each affected run.

## Upgrading to dividend currency conversion

This applies only to an IRA run whose files were written by a data job older
than the currency conversion (added 2026-11-16). A refusal that the run's file
"needs ECB conversion input" because the ECB recording is missing does not by
itself establish such a run. The evidence may only be missing.
[Check for missing ECB recordings and restore them first](#restoring-ecb-recordings).
Only once the run is established as written before the conversion,
replace that run with a fresh run, including
`operator approve` and the one-time warm-up. Published files may contain
pre-conversion dividend adjustments outside the recheck window. Preserve the
old run and its evidence. Boost needs no ECB input for valid positive USD
dividends. Recorded dividends with zero cash or a missing or malformed
currency now refuse, and none of the recorded SPY rows has either.

## What can go wrong, and what the step does

**The daily job and the delivery, at a glance.** The detail and the steps
are in the sections named in the last column; the list after the table is
for the recording and encoding steps.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `configured instrument N must be a plain ticker` | `marketdata bars` makes no request and writes nothing. Counting starts at zero. | Check entry N of `--instruments` for an empty field or a symbol outside `[A-Z][A-Z0-9.-]{0,9}`. Correct the list and retry. |
| `excluded [nonstandard ticker] from ...` or `[nonstandard ticker]` in an error | The label hides a symbol outside the plain ticker syntax. The accompanying reason explains the exclusion or refusal. | Use the date and field or row number to [find the symbol in the recording](#encoding). Different stocks can share the label. |
| A dividend's currency is uncovered, missing, malformed or has no usable ECB fixing within five calendar days | The job skips the adjustment and records a valid currency code or `null`. A universe member loses the ex-date session so ranking cannot cross the unknown adjustment. A required or held instrument refuses the stream. | Check the dividend's currency and the recorded ECB CSV ("Dividend currencies"). Never substitute dollars or zero |
| "ECB revised the <date> fixing" or "ECB history no longer contains the <date> fixing" | The firing refuses and preserves existing recordings | Look at the dated fixing on the ECB site. If the ECB really revised it, move the fx recordings aside into quarantine, as for other recordings, and let the next firing bootstrap again. Any IRA run whose files used the old rate needs a fresh run |
| "ECB published a <date> fixing after <date> was treated as complete" | The firing refuses and preserves existing recordings | Check the dated fixing on the ECB site. If the ECB really revised it, move the fx recordings aside into quarantine and let the next firing bootstrap again. Any IRA run whose files used the old rate needs a fresh run |
| "ECB recording chain is broken at <name>" | Publication refuses because a recording's predecessor boundary does not match | [Stop every data timer and preserve the evidence](#restoring-ecb-recordings). Restore missing or moved recordings only from a separate, unchanged copy of the recording files, before any later firing writes a new one. Never roll the server back to a snapshot. If either condition is unmet, keep the data timers stopped and stop for a person. |
| "stale ECB archive" or "incomplete ECB archive" | The firing warns, writes no FX recording and continues with existing recordings, granting no coverage | Let the next firing retry. Required foreign-dividend conversion refuses while coverage is incomplete |
| "invalid ECB recording <name>: ..." or "unreadable ECB recording" | A recorded ECB file fails the checks when it is loaded, so the run refuses; waiting does not clear it, because the file is already on disk | [Stop every data timer and preserve the damaged file](#restoring-ecb-recordings). Restore it only from a separate, unchanged copy of the recording files, before any later firing writes a new one. Never roll the server back to a snapshot. If either condition is unmet, keep the data timers stopped and stop for a person. |
| The ECB recording is missing or malformed, or converted dividend cash is outside 0 < cash < prior close | Missing or malformed ECB input refuses publication. Invalid converted cash refuses required or held instruments, naming ticker and ex-date. For universe members it removes that date's actions and excludes one session | Check the recorded input and the issuer's dividend notice. Preserve the existing recordings. [Restore missing or malformed ECB files](#restoring-ecb-recordings) only from a separate, unchanged copy of the recording files, with every data timer stopped, running jobs finished, no start by hand and before a later firing writes a new one. Never roll the server back to a snapshot. If any condition is unmet, keep the data timers stopped and stop for a person. Only a run written before conversion needs a fresh run for [the upgrade](#upgrading-to-dividend-currency-conversion). |
| `ti-data refused:` with `Massive grouped response for <date>` (including `Massive grouped response for <date>: bar N has a missing or repeated ticker T`), `grouped bars: bar N requires a nonblank ticker T` or `invalid result <N> from grouped bars` | The fresh answer failed before it was recorded. No new stream is published. Earlier recordings stay. | If a retraction was moved, [stop for a person](#a-recorded-retraction-with-a-bad-fetch-time). Otherwise, for a scheduled job, let the next firing retry. For `--refetch`, keep both jobs stopped and run the re-fetch again later. If it repeats, tell the orchestrator. |
| `the grouped and universe recordings of <date> hold different bars` | On replay the two files disagree. During `--refetch` the new answer disagrees with the universe and is not installed. Neither publishes a new stream. | Keep both files unchanged (the quarantined grouped file and the universe in a re-fetch). Stop for a person. Keep both jobs stopped after a refused re-fetch. |
| `is not the dividends recording of ...`, `the dividends recording's kind or window does not match its file name` (also `splits`) or `the <kind> recording holds a row that is not an object` | The [daily data job](#the-daily-data-job) refuses a recording if its header disagrees with its file name or any row is not a JSON object, even if the digest passes. | Leave the named file and the other recording for that window unchanged. Stop for a person. |
| `expected adjusted=false`, `bar N timestamp t is <date> in New York, expected <date>`, `bar N has a timestamp t that is not an integer`, `bar N has an out-of-range timestamp t (expected Unix milliseconds)`, `expected kind ...`, `expected session ...`, `Malformed: <file> has fetch time ...` or `Malformed: <file>: bar N has a missing or repeated ticker T (expected unique nonblank text)` naming a recording | The job refuses the recording on disk. No new stream is published. Recordings already made stay. `marketdata retract` can record a closure while bars exist. The jobs refuse the conflict when they reach it. | Never retract a day to bypass bad bars. Run [`marketdata verify`](#checking-recordings-before-an-upgrade). For a bad grouped file see [Re-fetching one grouped file](#re-fetching-one-grouped-file). Leave a bad universe in place and stop for a person. For a `retraction_` file see [A recorded retraction with a bad fetch time](#a-recorded-retraction-with-a-bad-fetch-time). |
| `ti-data refused: Malformed: universe <date> has fetch time ...` or `ti-data refused: Refused: the run's file <file> cannot be encoded again from its recordings (Malformed: universe <date> has fetch time ...)` | The grouped file supplies the bars. Boost can continue. Only the IRA job reads this fetch time, and only when encoding that session's snapshot in a new file or checking a published one that included it. No new stream is published at that firing. A later firing may go on. | Stop the IRA's job yourself. Leave the universe file unchanged and stop for a person. `marketdata verify` checks both files. |
| `ti-data refused:` The job reports an unusable Massive response, invalid results, a missing or inconsistent count, bad pagination, "exceeded 300 pages" or "exceeded 268435456 bytes" ("Recording") | The job discards the whole answer, including earlier pages. It writes no partial universe, no new action files for a failed window and no new stream. Earlier recordings remain in place. | Let the next firing retry. For `--refetch`, keep both jobs stopped and retry the re-fetch later. If the refusal repeats, give the orchestrator the endpoint and message. Preserve existing recordings. They do not retain the original status, counts or page links. |
| `Conflict: dividends row with invalid <field> in the window <from> to <to> (ticker <ticker>)` or the same for splits | The job kept the whole-market recording but cannot use the named field for a requested action, or cannot tell which ticker the row belongs to. No new stream is written. | Check the named window and field. Preserve the original recording and follow "Two recordings give different figures for one dividend" to quarantine and fetch the window again once the feed is correct. |
| `ti-data refused: Malformed: universe <date> has conflicting reference types for <ticker> at reference rows N and M (expected one type per ticker)`, or the same reason inside "the run's file ... cannot be encoded again from its recordings (Malformed: ...)" | No new stream is published. Earlier recordings stay. For the session being published, the universe recording is on disk and is read again at every firing, so the refusal repeats. For an older published file, the job re-checks it only when it is the requested file, a split or dividend recording reaching it changed, or manifest recovery takes it in (an unlisted newest file after a stopped run, or every file under `--rebuild-manifest`). That re-check gives the second form and writes no stream file at that firing. After a changed split or dividend or a manifest recovery, the manifest is not updated, so later firings keep refusing. A file checked only because it was requested is different: a later firing that does not request it goes on publishing, so that refusal alone does not keep the run stopped. Recordings ask Massive for common stocks only, so this means Massive's feed broke its own filter. `marketdata verify` names such a file before an upgrade ("Checking recordings before an upgrade") | Leave the recording in place and unchanged, and stop for a person: stop the IRA's job (and the adapter if a decision may be affected) yourself, since a later firing may go on. Tell the orchestrator with the date and ticker. A fresh warm-up reads the same recording and cannot clear the failure. Preserve it for all runs that share it. [Re-fetching one grouped file](#re-fetching-one-grouped-file) explains why a past universe cannot be replaced with a new listing. |
| `ti-data refused:` "no secrets file", "cannot read MASSIVE_API_KEY from the secrets file" or "MASSIVE_API_KEY is not set in the secrets file" | No file is written; the unit shows as failed. The key is never printed | Put the key on the `MASSIVE_API_KEY=` line of `secrets.env` (`sudo ti-secrets edit secrets.env`; the file is stored encrypted), then `sudo systemctl start ti-data` ("What can go wrong" under "The daily data job") |
| `ti-data refused:` "run ... has no stream yet: run the warm-up once first" | No file is written | Run the one-time warm-up with the date it names ("The one-time warm-up") |
| `ti-data refused:` "the run has no stream file, but the engine's log ... has read sessions through ..." (an IRA) | No file is written | Do not run the warm-up: the run's files are gone and the engine has read them. Stop every data timer, keep the run's folder and the engine's log as they are and bring it to the owner (never restore a server snapshot) ("A job for the IRAs") |
| `ti-data refused:` the engine's durable log "cannot be read", "is not an engine durable log", "holds no committed configuration input: start the engine first", "holds no committed input, so it names no run", or the run's first input "is not its configuration" | No file is written | Start the engine once (so `run.env` and its log exist), check `TI_RUN`, and keep a log that cannot be read as the engine wrote it, stop every data timer and bring it to the owner (never restore a server snapshot for it); never edit it |
| `ti-data refused:` "it is not a Boost configuration", "warm_up_start ... is not an NYSE session", "--backfill-from ... is not the configuration's warm_up_start", "session ... precedes the warm-up start", or "the Boost configuration ... is not the one the engine's durable log ... holds" | No file is written | Correct the date or put the configuration back as the engine started with it; an edited configuration is a new run |
| `ti-data refused:` "the history ... holds N sessions; the indicators need M", or Massive returns nothing for a trading day | No new stream is published. Recordings already made stay. | For a history that is too short, choose an earlier `warm_up_start` (more sessions) inside Massive's two-year window; once the engine has started, a changed `warm_up_start` changes the recorded configuration, so it needs a new run. For an empty answer, follow the Massive grouped response row above. |
| `ti-data refused:` "... differs from the stream its recordings and the engine log ... give now", or "cannot be encoded again from their recordings" (Boost) or "from its recordings" (the IRA) | No stream file is written at this firing, and the old file is not rewritten: the engine may already have read it. Boost checks every file at every firing, so its refusal repeats. The IRA checks a published file again only at some firings: the refusal repeats after a changed split or dividend recording or during manifest recovery, but if the file was checked only because it was requested, a later firing may go on publishing, so stop the IRA's job yourself until this is settled | For a failed grouped bar check, see [Re-fetching one grouped file](#re-fetching-one-grouped-file). For `Malformed: universe <date> has fetch time ...` or `Malformed: universe <date> has conflicting reference types ...`, follow the matching row above. For a moved or replaced retraction, [stop for a person](#a-recorded-retraction-with-a-bad-fetch-time). If the bracketed reason is `Conflict: dividends <id> differs between recordings` (or `splits`), copies with the same Massive id differ in a dividend's ticker, ex-dividend date, cash amount, currency or dividend type, or a split's ticker, execution date, split-from or split-to amounts. Quarantine the wrong recordings ("Two recordings give different figures for one dividend"). Other field revisions, such as the declaration, record or pay date, are recorded and kept but do not stop the job; the first copy read stands. Otherwise "A file already written differs" under "The daily data job": usually a new run with its own warm-up |
| `ti-data refused: Conflict: dividends <id> differs between recordings` (or `ti-data refused: Conflict: splits <id> differs between recordings`) | No file is written when copies with the same Massive id differ in a dividend's ticker, ex-dividend date, cash amount, currency or dividend type, or a split's ticker, execution date, split-from or split-to amounts. Other field revisions, such as the declaration, record or pay date, are recorded and kept but do not stop the job; the first copy read stands. Boost checks SPY. Momentum checks required and optional instruments and every listed universe member with a bar during the stream's sessions, including later joiners. | Check the figure against the issuer's notice and quarantine the recordings that hold the wrong one ("Two recordings give different figures for one dividend") |
| `ti-data refused: Conflict: dividends row without an id in the window <from> to <to> (ticker <ticker>)` (or `splits row without an id ...`) | No file is written when a recorded split or dividend has no usable Massive id, unless a ticker filter is given and the row's ticker is a non-blank string outside that set. A usable id is a string containing at least one non-whitespace character. Without one, the row cannot be told from a second copy of the same action, and a dividend counted twice would give a wrong adjusted history. The message names the kind, ticker and recorded window the row came from. Massive's feed has not done this so far | Look at the named recording (`ti-data` keeps one file per kind and window). Do not edit it: quarantine it as for a wrong figure ("Two recordings give different figures for one dividend") and record the window again once Massive gives ids; if Massive's feed has changed for good, tell the orchestrator |
| `ti-data refused:` "cannot be matched to any run", "names this run in its first records but cannot be read", or "does not follow its record hash chain" | No file is written | Write nothing, stop every data timer, keep the logs and folders as they are and bring it to the owner (never restore a server snapshot), who decides what is done with them: only for an old run's log, once its run has ended, does the owner move its folder and log aside as "A crash resume" says; never run a warm-up for a resumed run's new name |
| `ti-data refused:` "has more than one stream folder" | No file is written | As "A crash resume" and the message say: move the folder made by a warm-up for the new name out of `streams/boost/` (keep it, it is evidence) and start the jobs again. Never run a warm-up for a resumed run's new name |
| `ti-data refused:` "nothing shows it is that run's crash resume", case "a second start of a first run without a Run approval" | No file is written | Stop it and start a fresh run with its approval and its own warm-up ("A crash resume") |
| `ti-data refused:` "nothing shows it is that run's crash resume", case "a resume of a first run that committed only its configuration" | No file is written | Nothing of that run is kept: start a fresh run with its approval and its own warm-up ("A crash resume") |
| `ti-data refused:` "nothing shows it is that run's crash resume", case "a log that is not a copy of that run's records" | No file is written | It is not the crashed run's resume: resume the crashed run's own log with `engine -resume`; while the engine is still copying, run the job again once it listens. Never run a warm-up for a resumed run's new name ("A crash resume") |
| The adapter stops: "the stream file ... is refused", "the run's stream folder ... does not exist", the same folder and log messages as the row above, or "the delivery record ... cannot be read" | Nothing from any file is sent | "What happens to the file", "What can go wrong, and what the adapter does" |
| The adapter stops: "could not be read in full for the broker snapshot", or "the reconciliation owed ... could not be read" (this one only with an order due; with none, or during the Gateway's nightly restart, it waits: "What it sends, in order", step 2) | Nothing is written down or sent; the file stays | Check IB Gateway's link and the account's currency, then start the adapter again |
| `<account>: reading after the close could not stand for the close`, urgent, for the Traditional IRA only | Both snapshots are stamped at the read time with the reason. No decision was due, so nothing is withheld or ordered. If it lasts to the month's last session, that month's rebalance is withheld | Read this alert's full text on the reporter's other channels for the reason, and fix its cause before the month's last session. The reasons are in "The reading cannot stand for the close" under "What happens to the file". No message says it has ended: the dashboard stops listing it once a reading stands |
| You are paged: `decision withheld (stale-account-snapshot)`, or for the Traditional IRA `rebalance withheld (stale-account-snapshot)`, "The adapter's reading after the close could not stand for the close" | Both snapshots are stamped at the read time with the reason; the engine orders nothing for that session. A run's first reading that is not your starting book instead halts the account as unverifiable | "The reading cannot stand for the close" under "What happens to the file" |

**The recording and encoding steps.** A failure exits with status 1 and a
message on stderr for the scheduler. Files already installed stay in place,
including a file whose directory sync failed after the hard link.

- **The session has not settled.** A session is refused until an hour after
  its close (`--settle-minutes`, default 60), so an intraday price is never
  recorded as a close.
- **Massive returns nothing on a trading day.** Treated as missing data, not a
  holiday; nothing is recorded and the next run tries again. Closed days come
  only from the NYSE calendar.
- **Massive repeatedly returns HTTP 429, repeats a cursor, exceeds 300 pages or
  256 MiB of pages ("exceeded 268435456 bytes"), or redirects somewhere other than Massive.** Refused. A redirect elsewhere
  would carry the key, so it is never followed.
- **A Massive, ECB or sector-source response is too large or too slow.** All
  three clients read a body in chunks under a byte cap and an overall deadline
  (Massive 64 MB and 300 seconds; the two sector sources 32 MB and 180 seconds;
  the ECB's as above), so a response dripped slowly or far larger than
  expected is refused by name ("download exceeded overall deadline" or
  "download exceeded byte limit"), not left to hang the unit. When a source
  redirects, the redirect's own body is closed without being read, so no
  hop is read outside those limits; only the final answer is read.
- **The secrets file given to `python3 -m marketdata` is not a bare key or
  has no single `MASSIVE_API_KEY=` line.** Refused before any request, naming
  the file and never its contents ("is not readable text", "has more than
  one line and no MASSIVE_API_KEY= line", "has a line that is not
  NAME=VALUE", "needs exactly one nonblank MASSIVE_API_KEY= line" or "holds a
  key that is not one printable token"). Put the key alone on one line, or on
  one `MASSIVE_API_KEY=` line, with no quotes or spaces. Two more refusals
  have their own remedies:
  - "has a line break other than a newline": some line, a comment included,
    holds a carriage return anywhere but at a line's end, or another break
    such as a form feed, a vertical tab or a Unicode line or paragraph
    separator. Rewrite the file with plain newlines only (a Windows `\r\n`
    ending is fine), so no hidden break can swallow the key line.
  - "has an empty entry right after the MASSIVE_API_KEY= line": the line after
    the key is an entry with nothing after its `=` (or only `=`), which is the
    shape of a key wrapped onto a second line. Put the whole key on its one
    `MASSIVE_API_KEY=` line; if the empty entry is meant, put a blank line or a
    comment between the two.
- **A Massive, ECB or sector-source download is cut short.** A body that ends
  before the length its response stated (the connection closed part-way) is
  refused ("download ended before its stated length"), not read as whole: a
  cut iShares holdings file would still parse, and would be recorded as the
  session's sector reading with every stock past the cut unlabelled.
- **A recording is missing for a trading day** (a gap), or holds no bars.
  Backfill fetches a missing grouped file and refuses an empty one.
  The encoder refuses a gap.
- **A required instrument has no bar.** Refused, naming it and the sessions.
- **The split or dividend recordings do not cover the sessions**, or two
  recordings hold different copies of one action. Refused, naming the first
  uncovered day or the action.
- **Whole-market bars have the wrong date or adjustment flag, a bar row has
  a missing, blank or repeated ticker, the fetch time is not in the job's
  own shape, the file name disagrees with its contents, or two copies
  disagree.** The job refuses the entire session, even if only one
  unranked stock, or one the job never selects, is at fault.
  See [Recording](#recording) and
  [Re-fetching one grouped file](#re-fetching-one-grouped-file).
  The table above says when a later firing can go on.
- **A bar or row is malformed**: a price that is
  not a positive number, a high below the close, a volume below zero. For a
  stock written only as a universe member, or listed only in a universe
  snapshot, a bad bar or row or an adjustment that cannot be done leaves that
  stock out of the sessions it reaches instead (see above).
- **An adjustment cannot be done exactly**: a dividend whose previous session
  has no close for that stock, total cash on an ex-date at or above that
  close, a split and a dividend on the same date, two splits on one date, or
  a ratio or cash figure that is not a finite number of the right sign.
- **Sector recordings are missing or more than 7 days old** for a universe
  session. Refused.
- **A sector source redirects off HTTPS or off its two hosts.** Refused at
  every hop, not only the first; each recording names the URL its body was
  actually read from.
- **Sector labels for a past session**: `sectors` refuses a fetch for a session
  that is no longer the latest one, before each source is asked and as soon as a
  download finishes or fails late (so a late first file is never reported as a
  source that is down), and the encoder refuses a sector recording
  fetched before its session's close or at or after the next session's close.
- **A boost stream asks for more than one instrument.** Refused.
- **The ranker fails, cannot be run, or answers something that does not fit
  the request** (another session, a stock not in the snapshot, a stock named
  twice, stocks for a session that is not a decision session, no window),
  or does not answer within 60 seconds. Refused, naming the session
  ("universe 2026-11-30: the ranker refused: ...").
- **A bar or sector recording disappears or is replaced while `encode`
  runs.** Refused when it happens before one of the file's reads ("...
  disappeared during the encode", "... changed during the encode"); nothing
  is written. Encode again once the recordings are settled. A file replaced
  while it is open being read is read as listed. A recording that only
  appears meanwhile is not read (see "Memory the compact stream needs").
- **A cancelled session has price recordings.** Refused: either the day
  traded or the retraction is wrong; find out which before encoding again.
- **A retraction for a day that is not a session by the rules, without a
  reason, or recorded twice.** Refused. So is a `retraction_*.json` that is
  not a retraction recording (its kind or source is not what `retract`
  writes; the message names the file), two files recording the same
  session (under any names; the message names both), and a recordings
  folder that cannot be listed: it is never read as "no retractions". A
  folder not made yet has none. These checks apply wherever retractions are
  read: `encode`, `backfill`, `verify` and both data jobs.
  Both data jobs refuse every firing until a person acts: leave the files
  as they are, keep the message and **stop for a person**, as for
  [a recorded retraction with a bad fetch time](#a-recorded-retraction-with-a-bad-fetch-time).
  Never delete a retraction file to get past the refusal.
- **The NYSE calendar does not reach the year asked for** (it covers
  2022-2030). Refused; extend it and check it against NYSE's published
  holidays and early closes. A momentum stream's calendar lists a session
  past its last, so a momentum stream ending on 2030-12-31 is refused too.
  A Boost stream carries no calendar and does not look past its last
  session, so it is encoded through 2030-12-31.
- **A directory sync fails after installation.** The recording or stream is
  already in place. Check that it reads and keep it as [Recording](#recording)
  describes.

## What backs it

- ADR 0026, section 8 (the market-data step), ADR 0018 (durable files),
  ADR 0015 (event and schema versions) and plan.md section 4 (sectors).
- `adapter/marketdata/README.md` lists the commands and flags.
- `test_refetch.py` covers quarantine, credential handling, refusals,
  the refusal of a day a Boost or IRA run already published (or whose
  streams are missing or cannot be read, or whose manifest contradicts
  its file names), a later grouped or universe recording, a retraction
  under any file name, and a retraction recorded during the request.
- Tests in `adapter/marketdata/tests/`: `test_encode.py` (stream shape,
  adjustment, universe rows, byte-identical replays with the network
  disabled), `test_grouped.py` (raw status, New York dates across daylight
  saving time and recording names at fetch and replay), `test_forward_adjust.py` (the forward form
  agrees with the backward one, including two dividends on one ex-date and a
  split dated on a non-trading day just before an ex-date),
  `test_history.py`, `test_marketdata.py` (malformed pages, retries and empty
  action windows), `test_nyse_calendar.py`,
  `test_sectors.py` and `test_tidata.py` (the daily job: warm-up, daily and
  catch-up streams the Go validators accept, files numbered from 1, every
  refusal above including a late dividend inside a delivered file, the
  byte-identical second run, the key never printed, every timer firing
  against the settle time, the unit's timeout and checks, a durable log the
  Go engine wrote (`tests/testdata/boost-fixture.log`, written by
  `cmd/engine/data_job_log_fixture_test.go`), and the packed file: refused
  from a dirty tree, the same bytes for one commit, stamped with it). All use
  made-up data.
- `adapter/marketdata/tests/testdata/envelope_contract.go` decodes the encoded
  stream with the Go engine's own validators, refusing unknown fields, so a
  stream the engines would refuse fails the Python tests first.
- Boost and a cancelled session: `BoostRetractionTest` in `test_encode.py`
  (the day skipped beside a holiday, a half-day and a weekend, first and last
  in the stream, every refusal) and in `test_tidata.py` (the daily firings
  over it, the day confirmed with Massive or refused, a late retraction
  stopping the job with no file changed, and a closure Massive refuses to
  answer for stopping a warm-up but no daily firing). The IRA's job and the
  same check: `RetractionConfirmedTest` in `test_tidata_momentum.py`.
- Reading the retractions: `LoadRetractionsTest` in `test_encode.py` (a
  folder not made yet, one that cannot be listed, a file of another kind or
  source, two files of one session). The calendar's end: `CalendarEndTest`
  there (a Boost stream through 2030-12-31 encoded, a momentum one refused).
- A new IRA file read as the adapter reads it before it is listed:
  `StrictReadBeforeListingTest` in `test_tidata_momentum.py`, and
  `OneStrictReadTests` in `adapter/ibkr/tests/test_ira.py`, which puts one
  table of broken files through both the job and the adapter.
- The compact stream and retractions: `test_compact.py` (the stream's shape,
  a count per session showing no input is written per listed stock, each
  history against the closes the full stream's bars carry, bad data, every
  refusal, the CLI, the ranker asked one session at a time, and the streamed
  file byte for byte the stream `encode` returns, a recorded fixture whose
  stream must have the bytes the encoder wrote before it read one session
  at a time, with a stock ranked, dropped and ranked again keeping its whole
  window, recordings changed while it runs, an overflowing adjusted close,
  and a ranker that refuses or hangs), `test_memory.py`
  (`MomentumMemoryBudgetTest`: the momentum warm-up and daily firing inside
  the 64 MiB budget, and the fixture inside 19 MiB, on 2,000-stock sessions,
  every history its whole window; `MomentumStressMemoryTest`: bad bars for
  half the market every session, and a ranked set that changes completely
  every month, each adding under 1 MiB), and with the real Go ranker the Go validators and
  `tests/testdata/decision_equivalence.go`, which feeds the full and the
  compact stream of the same recordings through two fresh momentum engines
  and requires identical records: each record's id, type, schema version,
  payload, event time and recorded-at. The engine side is in the momentum
  universe chapter, [momentum-universe](momentum-universe.md).
- The IRAs' data job: `test_tidata_momentum.py` (the job's warm-up and its
  next morning's file byte for byte what `encode --ranker` writes, the
  daily file the compact stream's recorded bytes, the retracted session
  asked for only to confirm it, a second firing fetching nothing; the holdings read from a
  synthetic engine log: none, the last snapshot's, a fill since, the
  starting book's, no flag, a snapshot, fill or approval of an unread
  version, a broken record hash chain; the latest session's universe
  recorded from the same bars as its whole-market recording, its sector
  labels, a session with no labels left without a universe and the next
  morning carrying on, the month-end universe written by the catch-up after
  a missed month-start; a recording another job writes first; a missing
  file in the run's chain; a listed file moved out, which stops the job, and
  an unlisted one, which is written again; the ranker reading the checked configuration;
  exclusions named; a holiday month-end decided by the real Go ranker; the instance
  unit and its timer against Boost's), `test_memory.py`
  (`test_the_iras_data_job_warm_up_stays_inside_the_budget` and
  `test_the_iras_data_job_daily_firing_stays_inside_the_budget`: the job
  itself, with the real ranker, on the two-year fixture, its daily firing
  reading a log of a year of daily universe snapshots), `BoostBytesTest` in
  `test_tidata.py` (Boost's files keep their bytes), and the rehearsal
  (`deploy/rehearse.sh`: the instance refused while the secrets are locked,
  paging as `ti-data@trad-ira.service`, waiting before the first run, and a
  warm-up and a second firing as its unit runs them, on synthetic
  recordings, with the installed ranker).
