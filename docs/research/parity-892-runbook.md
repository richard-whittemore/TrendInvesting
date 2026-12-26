# Runbook: the D7-F IRA parity runs, by hand in QuantConnect (2026-12)

This is the step-by-step for the owner to run the four QuantConnect backtests
that check the Traditional IRA's real trading path: D7-F at a one-share
increment, the 1% cash buffer and the $0.10 rounding slack per buy
(`deploy/etc/engines/trad-ira.config`; ADR 0026, D7-F and the amendment of
2026-10-31). What the comparison checks, and why it is needed, is in the
[parity chapter](../manual/parity.md) and in
[the October parity note](parity-2026-10.md).

**Status (2026-12-24): the runbook is ready; no run has been made.** Results
are pending. A FAIL is a finding for the supervisor and the owner, never a
pass.

## Ground rules

- **You run the backtests yourself** in the QuantConnect web IDE. No browser
  automation and no QuantConnect API (supervisor's note of 2026-12-24).
- **Four backtests are planned. At most ten in total**, re-runs included.
  Each one costs 25 QCC of the Christmas credit. Re-run only a pair one of
  whose runs failed to finish (an error, a timeout, a cancelled run), never
  one that finished with a result you dislike.
- **Same-day pairs.** QuantConnect's data changes from day to day (its
  2026-10-16 data revision), so the two runs of a pair must be run on the
  same day: the in-sample pair on one day, the out-of-sample pair on another
  day. If one run of a pair has to be re-run, on that day or a later one,
  re-run both runs of that pair together on one day, into a new folder.
- **Nothing you download goes into the repository.** Everything is saved in
  `~/Desktop/Trend_Investing/data/parity-892/`, outside it.
- **Each day's downloads go in their own dated folder**, for example
  `~/Desktop/Trend_Investing/data/parity-892/2026-12-26/`. A re-run on a
  later day gets a new folder; never overwrite or delete an earlier file,
  and keep a failed run's files and report as they are (AGENTS.md rule 6).

## The four runs

| Order | Day | QuantConnect project name | What it is |
| --- | --- | --- | --- |
| 1 | Day 1 | `IRA_PARITY` | in-sample, 1998 to 2015, whole shares (the control) |
| 2 | Day 1 | `IRA_D7F_PARITY` | in-sample, D7-F at increment 1, 1% buffer, $0.10 slack |
| 3 | Day 2 | `OOS_IRA_PARITY` | out-of-sample, 2015 to 2026-06-30, whole shares |
| 4 | Day 2 | `OOS_IRA_D7F_PARITY` | out-of-sample, D7-F |

The names matter: the comparison expects a D7-F run's name to contain `D7F`
and refuses a mix-up. The settings (dates, starting cash, sizing) are
already written into each run's `main.py`; there is nothing to type in
QuantConnect's Parameters panel.

## Step 1: make the files to paste (once, on the Mac mini)

Open Terminal and run:

```sh
cd ~/Desktop/Trend_Investing/TrendInvesting
git pull
python3 research/edge-search/parity_892_compare.py render
```

It prints `wrote .../data/parity-892/paste` and creates, for each of the
four runs, a folder with two files. It never writes over a file already
rendered: if `paste` already holds any of them, it stops with exit 2
before writing anything (a write that fails part way, such as a full disk, also exits 2 and removes the files that render wrote), and you render into a new folder by naming it
(`python3 research/edge-search/parity_892_compare.py render ~/Desktop/Trend_Investing/data/parity-892/paste-2`). From then on, wherever these steps say `paste/<RUN>`, read the new folder (`paste-2/<RUN>`), never the earlier `paste`. The folder is refused if it is inside the repository, in any letter case of the checkout's name. A fresh render lists:

```
~/Desktop/Trend_Investing/data/parity-892/paste/IRA_PARITY/main.py
~/Desktop/Trend_Investing/data/parity-892/paste/IRA_PARITY/parity_export.py
~/Desktop/Trend_Investing/data/parity-892/paste/IRA_D7F_PARITY/...
~/Desktop/Trend_Investing/data/parity-892/paste/OOS_IRA_PARITY/...
~/Desktop/Trend_Investing/data/parity-892/paste/OOS_IRA_D7F_PARITY/...
```

`main.py` is the template `research/edge-search/momentum/ira_parity_log.py`
with the run's settings filled in. The IRA template has no T-bill rate
table, so no rates file is needed. The script refuses to write inside the
repository or through an existing symlink. `parity_export.py` is
`research/edge-search/momentum/parity_export.py`, copied unchanged. Paste
these files, not the repository's templates: the template alone will not run.

### Before day 1: check one Download Results file (no credits spent)

The comparison refuses a results file that does not carry its own
`backtestId` (Step 4), and no Download Results file from the web IDE has
been checked for one yet. Before running any of the four backtests, open
the **Download Results** file of any backtest you have already made (any
project; it costs nothing) in TextEdit. Look for a field named
`"backtestId"` (any ASCII letter case, for example `"BacktestID"`, is
accepted) at the top level of the file (directly inside its outermost
`{ … }`, not inside `orders` or any other part), whose value is text in
quotes made only of 8 to 64 ASCII letters and digits (no hyphens, spaces
or other characters), for example `"backtestId": "<letters and digits>"`,
and is exactly the Backtest ID shown on that backtest's page, letter case
included. The comparison accepts only such an ID: in Step 4 it is written
into `runs.txt`, which allows nothing else, and the file's `backtestId` must
equal it exactly. The word appearing somewhere else in the file does not
count. If the field is there and its value is such an ID, go on. If it is
not, or its value is empty, `null`, contains any other character or
differs from the page's ID, **stop and tell the supervisor before spending
any credits**: the comparison would refuse every run's file with exit 2.

Also run the comparison's own reader on the same file. It refuses the whole
file for a field name with a non-ASCII character, for a name repeated in any
letter case at any level, and for a `NaN` or `Infinity` anywhere, and each of
those would make every run exit 2. In Terminal, from the repository folder
(`cd ~/Desktop/Trend_Investing/TrendInvesting`), with the file's path in place
of `FILE`, this prints `OK` when the file passes and the comparison's own
refusal when it does not:

```
python3 -I -c 'import sys; sys.path.insert(0, "research/edge-search"); import parity_892_compare as c; c._load(sys.argv[1]); print("OK")' FILE
```

If it prints anything but `OK` (any traceback; its last line says what was
refused), **stop and tell the supervisor before spending any credits**.

## Step 2: set up a project in QuantConnect (once per run)

For each run, in the order of the table:

1. Sign in at quantconnect.com and open **Algorithm Lab**.
2. If a project with the run's name already exists, open it. Otherwise
   create a new **Python** project and rename it to the run's name exactly
   (for example `IRA_D7F_PARITY`).
3. Open the project's `main.py`. Select everything in it and delete it.
   Open `paste/<RUN>/main.py` (or `paste-2/<RUN>/main.py` if you rendered into a new folder; always the newest render) on the Mac (TextEdit is fine), select all,
   copy, and paste it into QuantConnect's `main.py`. Save.
4. Add a second file to the project named exactly `parity_export.py` (if it
   already exists, open it and delete everything in it). Paste the whole of
   the same folder's `<RUN>/parity_export.py` into it. Save.
5. The project must hold only these two files (QuantConnect's own
   `research.ipynb` may stay). Delete any other `.py` file left from an
   earlier run.
6. Leave the **Parameters** panel empty and the starting cash, dates and
   node as QuantConnect sets them; the code sets its own.

## Step 3: run it

1. Press **Build** (the compile check). If it reports an error, stop and
   send the supervisor the message; do not start the backtest.
2. Press **Backtest**. A run takes a while (expect an hour or more for the
   in-sample runs). It runs in QuantConnect's cloud; the page may be closed.
3. When it has finished, note the **Backtest ID** (in the page address and
   the results header) and the **status** (Completed, or an error).

## Step 4: save the results

Make the day's folder, named by the date the pair was run, for example
`mkdir -p ~/Desktop/Trend_Investing/data/parity-892/2026-12-26`. If the
folder already holds files from an earlier attempt, use a new folder
(`2026-12-26b`); never save over them. A pair is always run, saved and
compared together: if one run of a pair has to be re-run, on the same day
or a later one, re-run its partner on that day too and save both in the new
folder (the comparison
reads both runs of a pair from one folder, and their `Fundamentals`
readings must match). For each finished run, from its
backtest results page:

| What | Where in QuantConnect | Save as (in the day's folder) |
| --- | --- | --- |
| The results, with every order, its tag and its events (**the file the comparison reads**) | **Overview** tab, **Download Results** (a JSON file) | `<RUN>_results.json`, e.g. `IRA_D7F_PARITY_results.json` |
| The orders, as a table (a backup, not read by the comparison) | **Orders** tab, **Download Orders** (a CSV file) | `<RUN>_orders.csv` |
| The log | **Logs** tab, **Download Logs** | `<RUN>_logs.txt` |

The download lands in `~/Downloads`; move it and rename it exactly as shown.

The comparison needs each order's events (its fills and cancels, each with
its `orderId`, `orderEventId` and `fillQuantity`), either nested in every
order under a key named `events` (exact case), or as a separate `orderEvents` list (its name in any ASCII letter case) in the same file, not both. An `orderEvents` that is present but is not a list of events (`null`, a number, text or an object included) is refused. The comparison script itself reads `backtestId`, `orders` and `orderEvents` in the results file, and the execution settings in each IRA export record, in any ASCII letter case. The other fields it checks (an order's `id`, `tag` and nested `events`, an event's `orderId`, `orderEventId` and `fillQuantity`, and the runtime statistics) it reads in their exact case only. What it hands to cmd/parity is only the list of orders, each with its events attached; every field inside those orders and events is passed unchanged, and cmd/parity's Go decoder matches field names its own way (ASCII letter case ignored). Nothing else in the file is passed on. Any field name anywhere in the file that contains a non-ASCII character (a ligature, the Kelvin sign, a long s, a dotless i, a dotted capital I, or any other) is refused with exit 2, whether or not it looks like a field the comparison reads, and including the parts it otherwise ignores (for example chart or series names).

Then record each finished run in the day's folder, in a plain text file
named `runs.txt` (TextEdit: Format, Make Plain Text), one line per run,
exactly the date the run was made, the run's name, its backtest ID and its
status, separated by single spaces:

```
2026-12-26 IRA_PARITY <backtest ID> Completed
2026-12-26 IRA_D7F_PARITY <backtest ID> Completed
```

The comparison reads it: it stops with exit 2 if the file is missing, a
line is not in exactly that form or not a real date, a run of the pair has
no line, a run is listed twice or with a status other than `Completed`, two
runs share a backtest ID (in any letter case), or a results file does not
carry its own `backtestId` or carries one other than its run's line. A
results file without its `backtestId` is refused, not guessed at: nothing
else ties the file to the run recorded. If the pair's two dates differ, the
pair is a FAIL (not a same-day pair); and when both pairs are compared
together, a date shared by the two pairs is a FAIL too (the in-sample and
out-of-sample pairs are run on different days).

Also add one line per run to `~/Desktop/Trend_Investing/data/parity-892/runs.md`:
the date, the run name, the backtest ID, the status, and two runtime
statistics copied from the results page's runtime statistics:
**`Fundamentals`** (exactly `reads=<n> hits=<n>`) and **`IraParity`**
(exactly `delay=<n> logged=<n> bytes=<n> dummies=<n> lost=<n>`). The
`Fundamentals` reading shows which state of QuantConnect's data the run saw
(the 2026-10-16 data-revision rule); the comparison also reads both from the
results file. The two runs of a pair must show the same `Fundamentals`
reading: if they differ, the pair is a FAIL (the runs saw different data).
`IraParity` must end in `lost=0`; any other count is a FAIL (an IRA record
was never sent). Its `logged` count must equal the number of IRA export
orders (tag `IRAPARITY1 …`) in the results file; any other number is a FAIL
too (an export is missing from the download). Its `delay` must be the
run's, and so must the execution settings each exported month records (the
buy delay, the 25% rebalance band, the 5% price band, the $2 fee allowance
and, for a D7-F run, its increment, cash buffer and rounding slack), as
`build_variants.py` sets them over the template's own defaults: a month
recorded with other settings is a FAIL (the run was not the variant named).
An IRA export whose record is not a single JSON object, or repeats a key in
any letter case, stops the comparison with exit 2. A reading missing or not in exactly that form (whole
numbers, single spaces, nothing else; and for `Fundamentals`, at least one
read and at most two hits per read) stops the comparison with exit 2.

## Step 5: compare (anyone can run it; the supervisor normally does)

After day 1 (the in-sample pair), with the day's folder (here
`2026-12-26`):

```sh
setopt pipefail   # zsh; in bash: set -o pipefail
cd ~/Desktop/Trend_Investing/TrendInvesting
D=~/Desktop/Trend_Investing/data/parity-892/2026-12-26
python3 research/edge-search/parity_892_compare.py compare --pair is --dir "$D" \
  | tee -a "$D/report_is.txt"; echo "exit $?"
```

`pipefail` makes the line's exit the comparison's, not `tee`'s; `tee -a`
adds to the report file, so a repeated comparison keeps the earlier report
above the new one. The pair passes only when **both** the last line printed
is `exit 0` **and** the report's last line begins `Overall: PASS`. After day 2, the same with `--pair oos`,
day 2's folder and `report_oos.txt`. Always name the pair and its day's
folder: `--pair both` (the default) needs all four runs in one folder, which
the dated folders never hold, so it stops with exit 2.

For each run it reads `<RUN>_results.json` once, writes the orders, each
with its events, as the list `cmd/parity` reads (in a temporary folder,
removed afterwards), builds `cmd/parity` (in a temporary folder, removed
afterwards; at most 15 minutes for the build and 10 for each run) and runs
`cmd/parity -ira <RUN>=… -ira-months <RUN>=<months>
-ira-calendar ~/Desktop/Trend_Investing/data/parity/sessions_qc_history.json`,
with the months planned in October (`PARITY_MONTHS_IS` or `PARITY_MONTHS_OOS`
in `research/edge-search/build_variants.py`) and the comparator's own
thresholds, which the script never sets or changes. It first prints the
commit `cmd/parity` is built from (`cmd/parity source: commit …`) and the Go version, target (`GOOS/GOARCH`) and `GOROOT` of the compiler that builds it (`cmd/parity toolchain: …`; exit 2 if `go env -json` cannot name them), and stops
with exit 2 if the checkout has any local change anywhere, untracked files
included (`git status --porcelain --untracked-files=all` is not empty), an
ignored file the build would read (a `.go` file, `go.mod`, `go.sum` or
`go.work` that `git ls-files --others --ignored --exclude-standard` lists),
or an index entry marked assume-unchanged or skip-worktree (`git ls-files -v`),
or if `GOFLAGS` or `GOEXPERIMENT` is set in your shell (unset them first), or if `go env -json` reports any of `GOFLAGS`, `GOEXPERIMENT`, `GOTOOLCHAIN`, `CGO_ENABLED`, `GOAMD64`, `GOARM64`, `GOARCH`, `GOOS`, `GOROOT` or `GOFIPS140` other than its default (whether set in the shell or by `go env -w`; the default is what `go env` says with `GOENV=off` and those variables unset; the same check, and of the Go version, `GOROOT`, `GOOS` and `GOARCH`, is repeated after the build, and `go env` is read with `GOWORK=off` as the build is; each `go env` read may wait 900 s, as the build may, since a first run can download the `go.mod` toolchain, and there are three reads before the build and three after it, so a stalled toolchain can hold the run for up to 2700 s on each side of the build),
since the report would then name code that was not compared: the build
compiles more than `cmd/parity` and `internal/parity`, and runs with
`GOWORK=off`. It checks again once the build is done, and stops with exit 2
if the checkout changed or `HEAD` moved meanwhile. It prints each run's
`cmd/parity` report, then the run's PASS or FAIL, then
`Overall: PASS (provisional: cmd/parity PASS plus format checks; see the runbook, Step 5)`
or `Overall: FAIL`. Before each run's report it prints the run's line of
`runs.txt` (`<RUN> backtest <ID> Completed <date>`).

The verdict is `cmd/parity`'s own, read strictly: a run passes only when
`cmd/parity` exits 0, its report has exactly one line naming `Overall` and
that line is exactly `**Overall: PASS**`, and the word `FAIL` appears
nowhere in the report, and every row of its checks table is a PASS. The
script reads the checks table row by row: it must appear exactly once, in
`cmd/parity`'s exact form (header, rule line, rows, then a blank line), with
the run's seven IRA checks (`ira-months`, `ira-export`, `ira-plan`,
`ira-scale`, `ira-orders`, `ira-sequence`, `differences`) each exactly once,
for this run only and in that order, and each row's result agreeing with its
counts (no failures, and something compared unless the check is
`differences`). Which checks `cmd/parity -ira` runs and what each must show
is `cmd/parity`'s (ADR 0026, "Amendment (2026-10-18, owner decision): the
remaining parity scope"; the [parity chapter](../manual/parity.md), "The one
rule: no mismatch is ever excused").

Before anything is compared, each order's fill quantities are reconciled
with its `quantity` and final `status` (QuantConnect's order status number):
the quantity must be a nonzero number and the status one of QuantConnect's;
every fill must be in the quantity's direction (or zero); the fills may never
total more than the quantity; a Filled order's fills must total its whole
quantity; any other order's fills must fall short of it, and only a
PartiallyFilled, Canceled, CancelPending or UpdateSubmitted order may have
any fills at all (totals are compared within a billionth of a share per
share ordered, so fractional fills add up as written).

PASS = cmd/parity PASS plus format checks, the checks table read row by row
and the fills reconciled. The pass line still says provisional until the
supervisor records it as complete evidence for the limited-live checklist.

| Exit | Meaning |
| --- | --- |
| 0 | every run passed: `cmd/parity` exited 0 with exactly one `**Overall: PASS**` and no `FAIL` in its report, each run's `IraParity` says `lost=0` with `logged` equal to its IRA export orders, every exported month's execution settings and the `IraParity` delay are the run's, and each pair's two `Fundamentals` readings and `runs.txt` dates are the same |
| 1 | anything else from a run `cmd/parity` could compare: it exited 1, its report has a `FAIL` anywhere (a failing row of its checks table included) or no single `**Overall: PASS**` line, a run lost an IRA export or its `logged` count is not its IRA export orders, a month's execution settings are not the run's, or a pair's `Fundamentals` readings or dates differ, or the two pairs share a date; but when `cmd/parity` itself refuses a run's input (exit 2; for example a D7-F month missing a sizing field), the exit is 2, which takes precedence over a FAIL |
| 2 | `runs.txt` is missing or unusable or a results file lacks its matching `backtestId` (see Step 4), an IRA export's record is not one JSON object or repeats a key, or an input is missing, unreadable or of the wrong shape (no results file, no orders, an order without events, an event naming another order or repeated, events both nested (`events` in any letter case) and listed apart, a key repeated in any letter case, a repeated order id, a `Fundamentals` or `IraParity` reading missing or not in its exact form, a `NaN` or `Infinity` in a results file, an order whose fills do not agree with its quantity and final status, no calendar), the checks table of a `cmd/parity` report is missing, written twice, not in its exact form, not the run's seven IRA checks once each in order, or has a row whose result does not follow from its counts, the checkout has any local change (untracked files, ignored Go sources, assume-unchanged or skip-worktree entries included) before or after the build, or `HEAD` moved during it, `GOFLAGS` or `GOEXPERIMENT` is set or `go env -json` reports a Go setting other than its default, or `cmd/parity` could not be built, run (or timed out), or exited other than 0 or 1 |

Anything but exit 0 is a FAIL. Send the report file to the supervisor.

- **An unfinished D7-F month.** A month whose buys never went is recorded as
  unfinished. The template writes the D7-F sizing for such a month too, so it
  is planned as D7-F, but if `ira-plan` fails on one it is still a FAIL, to be
  reported, not explained away.
- **If the comparison stops with exit 2** on a results file (`no orders in
  …_results.json`, an order without a positive integer id or a text tag,
  `order … has no events`, an event whose `orderId` is not its order's, a
  repeated key), QuantConnect's download is not in
  the shape this script expects. **Stop: do not run any more backtests.**
  Keep the files as they are and send them to the supervisor, who decides
  how to read them, before any more of the budget is spent. The orders CSV
  is kept for that case, but the comparison cannot read it as it stands (it
  lacks the orders' fill events). The separate `orderEvents` list is read in
  the shape of the October orders listing's events (`orderId`,
  `orderEventId`, `time`, `status`, `fillQuantity`); no downloaded results
  file has been seen yet to confirm that QuantConnect writes it so.

## Budget

| Planned | Re-runs allowed | Total at most |
| --- | --- | --- |
| 4 (two same-day pairs) | 6, only for a pair one of whose runs failed to finish (a pair is always re-run together, on the same day or a later one, and counts as 2) | 10 |

## Where this is recorded

When the runs are made, the results (backtest IDs, `Fundamentals`, the
PASS/FAIL table, each failure) go into `docs/research/` and the
[parity chapter](../manual/parity.md)'s status. A pass is recorded there as
provisional: PASS = cmd/parity PASS plus format checks, the checks table
read row by row and the fills reconciled with each order's quantity and final
status (Step 5), until the supervisor records it as complete evidence.
Only then is it added to the limited-live gate checklist in the manual, as
the supervisor's note on the issue asks.
