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
  Each one costs 25 QCC of the Christmas credit. Re-run only a run that
  failed to finish (an error, a timeout, a cancelled run), never one that
  finished with a result you dislike.
- **Same-day pairs.** QuantConnect's data changes from day to day (its
  2026-10-16 data revision), so the two runs of a pair must be run on the
  same day: the in-sample pair on one day, the out-of-sample pair on another
  day. If one run of a pair has to be re-run on a later day, re-run both runs
  of that pair on that day.
- **Nothing you download goes into the repository.** Everything is saved in
  `~/Desktop/Trend_Investing/data/parity-892/`, outside it.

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
four runs, a folder with two files:

```
~/Desktop/Trend_Investing/data/parity-892/paste/IRA_PARITY/main.py
~/Desktop/Trend_Investing/data/parity-892/paste/IRA_PARITY/parity_export.py
~/Desktop/Trend_Investing/data/parity-892/paste/IRA_D7F_PARITY/...
~/Desktop/Trend_Investing/data/parity-892/paste/OOS_IRA_PARITY/...
~/Desktop/Trend_Investing/data/parity-892/paste/OOS_IRA_D7F_PARITY/...
```

`main.py` is the template `research/edge-search/momentum/ira_parity_log.py`
with the run's settings and the T-bill rate table filled in (from
`~/Desktop/Trend_Investing/data/rates/TB3MS.csv`). `parity_export.py` is
`research/edge-search/momentum/parity_export.py`, copied unchanged. Paste
these files, not the repository's templates: the template alone will not run.

## Step 2: set up a project in QuantConnect (once per run)

For each run, in the order of the table:

1. Sign in at quantconnect.com and open **Algorithm Lab**.
2. If a project with the run's name already exists, open it. Otherwise
   create a new **Python** project and rename it to the run's name exactly
   (for example `IRA_D7F_PARITY`).
3. Open the project's `main.py`. Select everything in it and delete it.
   Open `paste/<RUN>/main.py` on the Mac (TextEdit is fine), select all,
   copy, and paste it into QuantConnect's `main.py`. Save.
4. Add a second file to the project named exactly `parity_export.py` (if it
   already exists, open it and delete everything in it). Paste the whole of
   `paste/<RUN>/parity_export.py` into it. Save.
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

Make the folder once: `mkdir -p ~/Desktop/Trend_Investing/data/parity-892`.
For each finished run, from its backtest results page:

| What | Where in QuantConnect | Save as (in `~/Desktop/Trend_Investing/data/parity-892/`) |
| --- | --- | --- |
| The results, with every order and its tag (**the file the comparison reads**) | **Overview** tab, **Download Results** (a JSON file) | `<RUN>_results.json`, e.g. `IRA_D7F_PARITY_results.json` |
| The orders, as a table (a backup, not read by the comparison) | **Orders** tab, **Download Orders** (a CSV file) | `<RUN>_orders.csv` |
| The log | **Logs** tab, **Download Logs** | `<RUN>_logs.txt` |

The download lands in `~/Downloads`; move it and rename it exactly as shown.

Then add one line per run to `~/Desktop/Trend_Investing/data/parity-892/runs.md`:
the date, the run name, the backtest ID, the status, and two runtime
statistics copied from the results page's runtime statistics:
**`Fundamentals`** (for example `reads=… hits=…`) and **`IraParity`**. The
`Fundamentals` reading shows which state of QuantConnect's data the run saw
(the 2026-10-16 data-revision rule); the comparison also prints both from the
results file.

## Step 5: compare (anyone can run it; the supervisor normally does)

After day 1 (the in-sample pair):

```sh
cd ~/Desktop/Trend_Investing/TrendInvesting
python3 research/edge-search/parity_892_compare.py compare --pair is \
  | tee ~/Desktop/Trend_Investing/data/parity-892/report_is.txt
```

After day 2, the same with `--pair oos` and `report_oos.txt`. `--pair both`
(the default) compares all four.

For each run it reads `<RUN>_results.json`, writes the orders as the list
`cmd/parity` reads (`parity-892/work/<RUN>_orders.json`), builds `cmd/parity`
and runs `cmd/parity -ira <RUN>=… -ira-months <RUN>=<months>
-ira-calendar ~/Desktop/Trend_Investing/data/parity/sessions_qc_history.json`,
with the months planned in October (`PARITY_MONTHS_IS` or `PARITY_MONTHS_OOS`
in `research/edge-search/build_variants.py`) and the comparator's own
thresholds, which the script never sets or changes. It prints each check of
each run as PASS or FAIL, then `Overall: PASS` or `Overall: FAIL`.

| Exit | Meaning |
| --- | --- |
| 0 | every run passed every check, with `ira-plan`, `ira-scale` and `ira-sequence` all present |
| 1 | a check failed, or one of those three is missing from a report |
| 2 | an input is missing or unreadable (no results file, no orders in it, no calendar), or `cmd/parity` could not compare it or could not be built |

Anything but exit 0 is a FAIL. Send the report file to the supervisor.

- **An unfinished D7-F month.** A month whose buys never went is recorded as
  unfinished. The template writes the D7-F sizing for such a month too, so it
  is planned as D7-F, but if `ira-plan` fails on one it is still a FAIL, to be
  reported, not explained away.
- **If the comparison says `no orders in …_results.json`** or that an order
  has no integer id, QuantConnect's download is not in the shape this script
  expects. Do not re-run the backtest: keep the files and tell the supervisor,
  who decides how to read them. The orders CSV is kept for that case, but the
  comparison cannot read it as it stands (it lacks the orders' fill events).

## Budget

| Planned | Re-runs allowed | Total at most |
| --- | --- | --- |
| 4 (two same-day pairs) | 6, only for a run that failed to finish (a pair re-run together on a later day counts as 2) | 10 |

## Where this is recorded

When the runs are made, the results (backtest IDs, `Fundamentals`, the
PASS/FAIL table, each failure) go into `docs/research/` and the
[parity chapter](../manual/parity.md)'s status, and a pass is added to the
limited-live gate checklist in the manual, as the supervisor's note on the
issue asks.
