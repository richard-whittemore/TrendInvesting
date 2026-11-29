# IRA drill checklist: Traditional IRA (trad-ira)

Gate status: PASS

Owner decisions: plan.md §9 Phase 3 (2026-10-28), paper logins (2026-11-03, superseding the
2026-10-29 sequencing), the Traditional IRA's gate amendment (2026-11-04),
No Borrow Margin/fractional shares (2026-10-29); ADR 0026 points 1, 2 and 5;
ADR 0027 restart model. Use one copy per IRA installation, named
`ira-drill-checklist-trad-ira.md` or `ira-drill-checklist-roth-ira.md` in this
same directory. `go test ./internal/manualaudit/` audits the template and every
`ira-drill-checklist*.md` copy there. Nothing here authorizes sending, including to paper.

Every step is mandatory. Fill its blank row for the first attempt with an ISO
date (`YYYY-MM-DD`), PASS or FAIL, and an outcome/evidence reference. For each
retry, keep the earlier row and add a new dated row with the same Step id below
it, in chronological order; attempts on the same date retain their row order.
Every recorded attempt needs a valid date, outcome and evidence, including
failed attempts. The latest attempt for each step determines its status: a
blank or latest FAIL keeps the gate pending, while a later PASS resolves an
earlier FAIL without erasing it. Only Richard signs the last row and changes
Gate status to PASS after every step's latest attempt passes. The latest
owner-signoff date must be on or after every other step's latest attempt
(CONTEXT.md: "IRA dry-run gate"). Use exactly five cells enclosed by leading
and trailing pipes for every attempt; do not put pipes in evidence text, even
escaped ones. Malformed attempt rows fail the audit.
`go test ./internal/manualaudit/` rejects a passed gate with missing, undated
or latest-failed steps, or a sign-off that predates a later attempt. Evidence paths must be private; record
logical instance names only, never account numbers, credentials or screenshots
with identifiers. Mask `DU` plus **letters and digits** (lesson L12).

| Step | Owner action and expected result | Date | Outcome | Evidence / observation |
| --- | --- | --- | --- | --- |
| paper-free | Confirm the IRA has its own paper login and paper account, separate from Boost's (2026-11-03 owner decision; the 2026-10-29 sequencing on one paper account is superseded). | 2026-11-28 | PASS | The IRA logs in on its own paper login through its own Gateway (port 4003, adapter client 12) since 2026-11-04; Boost keeps the joint paper login on port 4002. |
| no-borrow | Confirm the real IRA is No Borrow Margin in Client Portal. | 2026-11-28 | PASS | Owner, 2026-11-28: set the same as the Boost account. An IBKR IRA cannot borrow cash, and the engine spends only the cash it holds (total-cash rule, owner decision 2026-11-02). |
| no-borrow | Confirm the real IRA is No Borrow Margin in Client Portal. | 2026-11-29 | PASS | Correction of the 2026-11-28 note: Boost's joint account does borrow (exposure up to 1.5), so the IRA is not set the same as Boost. Owner, 2026-11-29, Client Portal Account Configuration: the Traditional IRA's account type is Cash, which cannot borrow. Independently, the IRA's configuration caps exposure at 1.0 and funds buys only from cash held (total-cash rule, owner decision 2026-11-02). |
| fractional | Confirm fractional trading enabled on the real IRA; confirm M6b adapter/reporting readiness before paper. | 2026-11-29 | PASS | Owner, 2026-11-28: fractional trading set the same as the Boost account. An IBKR what-if order on the IRA paper login (checked by IBKR, never placed) refused 0.5 share of SPY with error 10243 (fractional-sized order cannot be placed via API) and accepted 1, 1.0000 and 2.0000 shares; no order was left open. Owner decision 2026-11-29: the IRA keeps D7-F with fractional_increment 1, so every order is whole shares; the adapter stays at account snapshot version 6 (docs/manual/momentum.md, D7-F section). |
| market-data | Confirm the username's IBKR market-data subscriptions and permissions cover every IRA stock, SPY, IEF and SHY; fresh recorded marks arrive. | 2026-11-28 | PASS | Owner, 2026-11-28: the same subscriptions as Boost. Marks for every ranked member are recorded at each close with a resolved contract; IBKR gives no last price, as for Boost, so the price band compares with the official close (ADR 0026 point 3, amended 2026-10-18). |
| same-day | Run the installed IRA's same-day probe before leaving the server; record its PASS (lesson L10). | 2026-11-29 | PASS | Paper start of run-ira-2026-11-29: adapter probe --mode paper --expect-batch printed probe: passed (mode=paper client_id=12 sending=on; reconciled positions=0 open_orders=0 executions=0; 1930 warm-up inputs answered; account snapshot version 7 with settled cash unavailable; no order released and none refused for a missing mark; no decision yet). |
| gateway-restart | Restart Gateway and confirm login and the adapter recover; if a login dialog stalls, follow gateway-login.md (lesson L4). | 2026-11-25 | PASS | After the 2026-11-25 reboot the IRA Gateway logged in at 16:45Z unaided; the adapter connected and reconciled as matched with no positions (run-ira-2026-11-25). It also rode through the nightly restarts of 11-17 and 11-18 unaided. |
| logged-out-page | During Gateway logout confirm the urgent logged-out alert arrives on both configured channels; acknowledge only after recording it (L4). | 2026-11-25 | FAIL | After the 2026-11-25 reboot the urgent IB Gateway (trad-ira) is logged out page reached Pushover; the owner found no such page on ntfy, only the later logged in but IBKR's servers are unreachable message. DNS failed on the server after the reboot and the owner's ntfy server first failed to bind, so delivery on both channels is not shown. |
| logged-out-page | During Gateway logout confirm the urgent logged-out alert arrives on both configured channels; acknowledge only after recording it (L4). | 2026-11-29 | PASS | Gateway alerts are operational: ntfy and the alerts repository always, Pushover only near a session (weekdays 05:30-16:00 ET; docs/manual/alerts-and-dashboard.md, paging). The owner received the 2026-11-25 logged-out page on Pushover (session-near). On 2026-11-29 (Sunday) the reporter, run with this Gateway's settings and a stand-in journalctl giving IBC's LoginState is LOGGED_OUT, paged IB Gateway (trad-ira) is logged out after the ten-minute grace with its remedy; the owner received it on ntfy. The real Gateway stayed logged in. Both channels shown. |
| withheld-page | Rehearse a withheld IRA decision and confirm its urgent rebalance page and reason on both channels; quiet success is a failure (L11). | 2026-11-29 | PASS | Fake venue only, evidence /tmp/ira-withheld-a63s68us: the synthetic January with SPY's month-end bar removed; the installed engine withheld the 2025-01-31 decision as missing-bars and released no order. The reporter, baselined on the log before that close and run on the whole log with ntfy and pushover, sent the urgent rebalance withheld (missing-bars) page with its reason; the owner received it on both Pushover and ntfy. |
| restart-hold | Run missed-rebalance.md's fake-venue restart drill: sells working, buys absent, deliberate stop, fresh approval, restart; observe rebalance-in-progress and no released orders. | 2026-11-29 | PASS | Fake venue only, evidence /tmp/ira-drill-s5tezgv8 (deploy/rehearsal/ira-drills.py --interactive): STOPPED with sells working and buys not released; the fresh approval stated the fake's book and the rebalance in progress; HELD as rebalance-in-progress with no order released; the old sells' cancellations were refused as never released by this run. |
| clearance | Richard confirms fake orders cancelled, records operator rebalance-cleared and observes it delivered without a refusal; January's abandoned buys stay absent. | 2026-11-29 | PASS | The owner recorded operator rebalance-cleared for the fake's sells after the fake confirmed them cancelled; the drill printed CLEARED (recorded, no refusal) and January's abandoned buys stayed absent. Evidence /tmp/ira-drill-s5tezgv8. |
| missed-recovery | Next synthetic month decides afresh; targets, orders and terminal state equal the on-time control; unchanged holdings/cash after fake cancellations. | 2026-11-29 | PASS | RECOVERED: the next synthetic month decided afresh with targets, orders and gate outcomes equal to the on-time control, both phases planned, no refusals, holdings and cash unchanged by the fake cancellations; FAKE ONLY, no adapter or broker connection. Evidence /tmp/ira-drill-s5tezgv8. |
| real-month | Gate half 1: one real month-end decided cleanly in dry-run, correct inputs, no withheld picks/refusals, no send=true; Richard reads the decision and summary. For the Traditional IRA, about one week of clean dry-run deliveries instead (2026-11-04 owner decision). | 2026-11-19 | PASS | Owner decision 2026-11-04 (about one week of clean dry-run deliveries instead): sessions 11-16, 11-17 and 11-18 each delivered clean, 12 of 12 inputs answered, none struck: three clean sessions, the threshold the owner set for Boost's gate. |
| rehearsed-month | Gate half 2: one recorded month replayed through the installed server engine with -as-of; decision clean, same intended decisions as the recorded dry-run over identical inputs; private evidence retained. | 2026-11-29 | PASS | Owner decision 2026-11-29: counts the fake-venue month, since the IRA had no decided real month-end to replay. The installed server engine replayed the recorded synthetic month (January to February 2025) with -as-of; the control decided February cleanly, and the restarted run's targets and orders equalled it over identical inputs. Synthetic, not a recorded IRA month. Evidence /tmp/ira-drill-s5tezgv8. |
| owner-signoff | Richard dates/signs this checklist only after both gate halves and every drill pass. Paper remains a separate gate; no order was sent. | 2026-11-29 | PASS | Richard signed in chat on 2026-11-29: I sign the IRA gate. Signed after every other step's latest attempt passed; no order was sent. Paper remains a separate gate. |

Commands and expected lines: [Rehearsing a month and restart drill](missed-rebalance.md#rehearsing-a-month).
Gateway/login and alert checks: [Gateway login](gateway-login.md),
[alerts](../manual/alerts-and-dashboard.md). Same-day probe:
[first dry-run day, Traditional IRA](first-dry-run-day.md#the-traditional-ira-its-engine-warm-up-adapter-and-same-day-probe).
If a check fails, leave the gate pending, retain the failing evidence and record
remediation and a new dated row with the same Step id; never erase the failed
result (AGENTS.md).
