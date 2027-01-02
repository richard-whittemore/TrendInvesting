# Alerts, the daily summary and the dashboard

## What they do and why they exist

Two small programs watch an account's record of what the engine did and tell
you about it, so you do not have to go looking.

- `reporter` reads one account's log and sends your phone an alert whenever
  something needs your attention, and optionally a daily summary: what you
  hold, what the strategy wanted, the orders and fills, and whether your
  account is beating SPY. The two go to different places on purpose: an alert
  is an incident notification, routed by the paging invariant below; the summary is routine
  and arrives only on your own ntfy server (see "Where alerts go").
- `dashboard` shows the same summary as a web page, one section per account,
  with a chart of your equity against SPY and a light or dark colour choice.
  It is read-only: you cannot click anything that changes the system. It shows
  the account's whole history, from its first day, across every restart and
  upgrade (see "The history across restarts" below).

Neither can place, change or cancel an order, and neither talks to the broker.
They only read.

A third, the triage job on the Mac mini, reads each alert issue and writes
one comment analysing it, with Claude Code ("Alerts analysed by Claude",
below). It too places nothing and only reads the server.

## Paging invariant

Every alert has a **class** independent of its delivery severity.
**Capital-safety** incidents reach Pushover and the alerts repository immediately
in every scheduled-window, session-near and resolution cell. These include
Degraded/Halted, reconciliation mismatch, order anomalies (unacknowledged,
refused or sale withheld), the kill switch, a withheld momentum decision or
missing mark, and a failed engine, adapter or Gateway service while a session is near. The outside
Healthchecks heartbeat is capital-safety and remains outside the reporter.
A failed-unit page the reporter cannot record, because the lock of
`unit-failures.json` cannot be got within 10 seconds or the record cannot
be read, is routed as near
whatever the time, so it reaches Pushover too ("Maintenance windows", below).

**Operational** incidents include failed units outside that trading exception,
Gateway logout, reset waits, data jobs, Flex, memory, CPU steal and the network watchdog. The rule is **a page only when it makes sense**: the orchestrator acts on operational alerts first.
With `TI_ESCALATE_AFTER` at its default `session`, an operational incident reaches
Pushover only when a session is near: weekdays 05:30–16:00 ET on an NYSE session
day. The period still ends at 16:00 ET on an NYSE early-close day (a 13:00
close), on purpose: jobs that run after a short day's close still fall inside
it, so their failures still page. Outside that period it stays on the alerts repository and ntfy. An incident
still open at the next session-near period pages then, once, followed by the
hourly reminder for incident kinds that support reminders; timer-job failures do not repeat
(see the failed-unit row under “What can go wrong”). Weekends and NYSE holidays are skipped. This is both the shipped
setting and the built-in default when `reporter.env` is missing.

Detection grace still applies: Gateway logout retains its ten-minute grace
outside restart windows; adapter 1100/2110 evidence must first persist for
three continuous hours without restoration. Reset waits are noticed immediately. Near a session,
operational incidents page after that existing grace. A duration such as `30m`
keeps the delay behaviour outside session-near: its clock starts at first
observation, before grace.
`0` keeps immediate delivery after detection grace,
subject to scheduled windows. An incident is open while the reporter still
observes its cause. Closing a GitHub issue by hand does not prove recovery.

Recovery before eligibility normally sends no Pushover message. **An
undelivered unit failure is paged at recovery.** If the reporter recorded the
failure but no channel has a recorded send of its page, it marks the
episode over and sends `HOST: UNIT failed and recovered` once to the
channels eligible then, before closing anything. A channel that only
holds the key with no send time, or only a reminder, does not count as
delivered. Pushover gets the page when it is eligible under the usual
routing if delivery is still owed; it is one priority 1 message with no
emergency receipt. If no channel takes the page, even because none is
eligible, the reporter keeps the episode, marked over, returns a delivery
error and retries on later checks. That stops the heartbeat ping except
for jobs checked only for recovery, such as the data job, whose delivery
errors go to the journal. A failed save never holds the page back: it is
sent, says the state could not be saved, and the error is returned.
A new failure pages first. If it reuses the invocation ID of an episode
whose recovery page is still owed, the new episode uses a time-based key
and keeps the real invocation ID for maintenance holds and delayed hooks.
A later failure naming any run of an episode that is still open or still
owes its page pages again rather than being taken for a stale repeat.
A failure hook with no working channel still records what it was given
before it fails: a new episode, a later run of the episode already open (so
a healthy sample read before it cannot end that episode; a later run already
recorded has its failure time moved to this hook's), or, for a reused
invocation whose recovery page is still owed, a new time-keyed episode. A
recovery before the next check then pages it. A held failure of the Gateway
port guard is taken as recovered when its window closes only if the unit was
seen well after it was held; otherwise it pages, even if an earlier episode
of the same run already ended.

For a failed unit, the reporter skips the Pushover delay on each firing
when it cannot save the escalation start and cannot reconstruct it from
the saved record. This can happen if a quiet window is removed early.
The default `session` restriction, scheduled IBKR quiet windows and
maintenance holds still apply.

The reporter reads the adapter's `/etc/trend-investing/ibkr-maintenance.json`.
A missing file means no windows. Outside session-near, an operational incident
inside a window is marked **scheduled IBKR interruption**, reaches only the
alerts repository and ntfy, and never reaches Pushover while the window lasts.
[Flex token expiry](reconciliation.md#flex-token-expiry) follows the same
timing without the marking, since maintenance does not cause an expiry.
A missing or invalid date leaves a deferred urgent page on its original
schedule. A clock correction cannot lower the stage for the same expiry
date or trigger a second urgent page.
Only a channel's first delivery inside a window carries the marking; a channel
already told before the window opened gets no further message about the
incident until the window closes, when its reminders resume. Pushover's
reminders also wait for the escalation delay, as the next sentences describe.
With a duration setting, an open incident's escalation delay starts at the
window's exact end; `session` waits for session-near. Overlapping
windows form one continuous window. Capital-safety is never quieted by this rule.
For incident kinds that support them, operational reminders are never shorter than the existing hourly interval;
a longer escalation period lengthens that interval. The escalation delay governs
the first Pushover; a scheduled IBKR window that closes after a Pushover was told
also restarts that delay from the window's end, so Pushover's reminders resume
only then plus the delay (ntfy and the alerts repository resume when the window
closes). Resolution clears the incident's escalation clock. If the same
failed run reopens, the full delay starts from the new observation. For a
resolve-only job, that is when systemd reports the failure under the lock.
A failure hook keeps its own observation time from before the lock wait.
A broken history whose break changes kind at the same link keeps the
earliest kind's clock, so its Pushover page is no later than it would have
been had the kind not changed ("The history across restarts").
On entry to a quiet IBKR window, the reporter cancels only outstanding Pushover
emergencies that were operational when sent; on recovery, it cancels all
outstanding emergencies for that incident. The class is recorded with each
receipt at send time; a capital-safety receipt is never cancelled except on
recovery. The end of session-near alone never cancels an emergency. Cancellations
use the receipt cancel API. Failed cancellations are
retried when that incident's delivery or recovery processing runs and its channel
is configured and available, even after the window closes or escalation becomes
eligible. An explicit maintenance hold on the Gateway returns before its delivery
routing, so pending Gateway cancellations wait through those held outage firings.
A channel set aside waits until it is available again. Each retry cancels only the receipts
captured for that incident when cancellation was requested; a new incident's
emergency is never added to an older request. Retries stop after success or receipt
expiry; a missing receipt cannot be cancelled and expires on Pushover's timer.
Older channel-wide cancellation markers lack receipt ownership and are not
replayed: their receipts remain for a later observed recovery or normal expiry,
so an upgrade cannot guess away a newer incident's emergency.

A newest `gateway-start: reset wait: login refused at` line counts only from
23:40 to the same night's first 01:00 ET, and only on the night it was written.
`reset wait: interrupted by stop` is not an active wait. The start program is
waiting out IBKR's reset hour after a refused login; if no login has completed
by 01:10 ET, ten minutes after the reset night ends, it pages as a logout: the
clock triggers that page, not a fresh refusal. With the default setting that
hour is outside session-near, so ntfy and the alerts repository have it then
and Pushover follows when the next session is near. This does not establish whether the password is correct.
Gateway detection reads IBC's journal plus the existing adapter 1100/2110 rule:
only a continuous loss of at least three hours without restoration or successful
reconciliation counts as a Gateway outage. Plain API reconnects do not restore
the link. A Gateway that keeps failing to start also counts as logged out,
whatever its journal says: three or more restarts, by systemd's own count,
since it was last quiet (active, with no new restart, at two firings in a
row). A loss strictly older than that Gateway's newest completed login no
longer counts; a stopped adapter then keeps only its own failed-unit page
([The Gateway is logged out](server.md#the-gateway-is-logged-out)). When IBC's newest login event is a completed login with no later
logout, the title is “IB Gateway is logged in but IBKR's servers are unreachable”.
When IBC's newest login event is a start-script line, or the login screen of a
restart still waiting for its login, the title is “IB Gateway: IBKR's servers
treated as unreachable (login status unknown)”, with the same no-hand-restart
remedy: only IBC's own logout or refused-login lines select “IB Gateway is logged
out”, and that page dates the outage from when it was first observed, since
the logout itself may be newer.
The host Gateway incident key, detection grace, routing, reminders and
resolution are unchanged; the host's Gateway state keeps the notice selected
(`ibkr_unreachable`) until the incident closes or IBC shows a logout. Inside a scheduled window or
off-session with the default policy, it reaches the orchestrator's channels
(the alerts repository and ntfy). The link-only notice reports IBKR's servers
unreachable from a logged-in Gateway for over three hours (elapsed time,
scheduled IBKR windows included) only when a qualifying three-hour loss
establishes the outage at that firing; an incident held open without one says
instead that an adapter reports a lost IBKR link that has not been restored,
or, with no current loss evidence, only that the incident is still open after
an earlier unreachable report, and, when the Gateway keeps failing to start,
says that too. The Pushover page
carries the title and its what-to-do text, not this body. When the check has current loss evidence, the full message names the affected accounts by their adapters' unresolved loss
evidence; other accounts' trading status is not established. The Gateway healer
acts only when an adapter stops at the end of a scheduled window.
Do not restart the Gateway or start the adapters yourself. The healer may
still be on its way to its own adapter start, and an adapter may be handing an
order over; no check you can run by hand rules either out. Read the healer journal
of the Gateway that sent the notice, for diagnosis only: for Boost
`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`, for the IRA
`journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. Then,
inside a scheduled IBKR window, wait for the Gateway healer; otherwise stop and
tell the developer, and give them the healer's row for this outage. A
`login-problem`, `order-busy`, `guard-unreadable` (it could not tell whether an
order is being handed over) or `owner-stopped` row says why the healer stood
down. Use that row for diagnosis only. It never authorizes a hand restart.

Each Gateway has one owning reporter. Boost watches `ti-gateway.service` and
only `ti-adapter-boost.service`; its titles, incident key and
`host-gateway.json` record stay the same. The Traditional IRA's reporter
watches `ti-gateway@trad-ira.service` and only `ti-adapter@trad-ira.service`.
Its titles name “IB Gateway (trad-ira)”, its incident key ends in `/trad-ira`,
and its record is `host-gateway-trad-ira.json`. Logout, unreachable-IBKR and
reset-wait notices share that Gateway's incident; recovery of one Gateway
cannot resolve the other's page or maintenance hold.

**When Gateway state writes fail.** The firing reports the error and sends
any due page. If the last save before the page failed, the full notice and
Pushover title start “State not saved. Acknowledge by hand.” Acknowledge
each such emergency. Without its saved receipt the reporter cannot cancel
it, and a login before any delivery was saved may bring no all-clear. These
limits apply to an incident the restart count alone opened as well: if no
write of it survives, a later page of the same outage can be classed afresh.

- If the reporter cannot save a new outage start, it skips the ten-minute
  grace and treats any `TI_ESCALATE_AFTER` duration as elapsed. The same
  applies when the clock steps back and the reporter cannot save the
  corrected start. The default `session` restriction, scheduled IBKR quiet
  periods, restart windows and explicit maintenance holds still apply.
- If a scheduled window is removed or a reset wait ends early, the reporter
  moves the saved end time back to the first check that finds the hold has
  ended, and a `TI_ESCALATE_AFTER` duration counts afresh from that check.
  Detection grace, the default `session` restriction, any later window or
  hold, and each channel's reminder interval still apply.
  After a backward clock step, a delivery time during reset night alone
  cannot waive logout grace. It may belong to an immediate reset notice.
- If the reporter cannot save the first or replacement restart baseline,
  the firing fails with the `reporter: write state` warning. The restart
  rule cannot detect a Gateway that keeps failing to start until a save
  succeeds. Check the unit by hand with `systemctl status ti-gateway.service`,
  or `systemctl status ti-gateway@trad-ira.service` for the Traditional
  IRA's Gateway.
  The failed save alone raises no page and cannot close an open outage
  or suppress a due reminder.
- A channel whose delivery could not be saved can get a page at every
  eligible firing. A saved delivery keeps its deadline unless the clock
  steps back past it. If the reporter cannot save the corrected delivery
  time, that channel is due immediately when eligible. The first successful
  save restores the reminder interval for every corrected channel, including
  those still waiting to send in this firing and those currently ineligible.

Once the reporter saves a delivery or corrected delivery time, that channel
waits one hour from the saved time, or the configured escalation period if
longer. This holds across reporter restarts. A save before delivery alone
cannot establish that the channel took the page. An all-clear can also
repeat until saved. After a completed login, the all-clear (the GitHub
issue's close and the Pushover cancel) waits for the first save that holds
the login: while no save works, the issue stays open and a sounding Pushover
emergency keeps sounding, so acknowledge it in the Pushover app.

The instance reads its restart times directly from
`/etc/trend-investing/gateway-INSTANCE.env` (`-gateway-instance-env`; INSTANCE
is the Gateway's instance name), without
replacing Boost's environment settings. A missing file quietly skips that
instance's check (Roth today); an unreadable or invalid file fails the firing.
All the detection grace, paging policy and hourly reminder rules above apply
separately. The IRA's logged-out alert, and only that alert, names `sudo systemctl restart ti-gateway@trad-ira`
as its remedy. The IRA's IBKR-unreachable notice gives no restart: it names
`journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`, the healer
started by that adapter's failure hook, and refuses a hand restart as Boost's does. A failed `ti-gateway@trad-ira.service`
also uses the normal failed-unit page, shared by its hook and all reporter
instances so they do not page it twice. Near a session it has the same
capital-safety classification as a failed joint Gateway.

An instance Gateway that is stopped (`ActiveState=inactive`) and not enabled
(`UnitFileState=disabled`, `masked` or `masked-runtime`) is treated as switched
off by the owner. Provisioning installs the unit disabled, and the owner runs
it with `systemctl start`. A failed or stopping (`deactivating`) Gateway keeps
its check, as does every state other than `inactive`. Other recognized unit
file states, including `enabled` and `enabled-runtime`, also keep the check.
For a switched-off instance the reporter prints one plain line saying the check
was skipped and why. An old refused login then sends no new page or reminder.
Any open Gateway incident for that instance is resolved through the usual
delivery path, which closes its alert issue. This resolution does not mean
IBKR was reached. A failed resolution is retried at the next firing.
If systemd cannot be read, or its unit file state is empty or unrecognized,
the firing fails and cannot treat the Gateway as switched off. Journal evidence
still pages and reminds as usual, and the failed sample breaks the restart
rule's quiet streak without changing its baseline. The joint Gateway always
keeps its check. Failed units also page through the failure hook and the
reporter's `-units` check.

An IBC logout or refused login keeps the logged-out wording and remedy,
regardless of adapter evidence. An adapter journal read or parse failure cannot
suppress that IBC-established outage: decide and deliver the outage when due,
then return the fault as the firing's error, even during grace or maintenance.
The reporter's failure page remains open and its outside heartbeat is withheld.
An open outage still needs a completed login, restoration or reconciliation
at least as new as its first observation to resolve; journal silence and adapter
stops or restarts cannot supply recovery. There is one exception: an instance Gateway switched off by the owner, as
described above, has its incident resolved without establishing that IBKR was
reached. An outage found by the restart count alone is titled “IB Gateway:
IBKR's servers treated as unreachable (login status unknown)” at every page and reminder, whatever
a later sample or link evidence shows, and refuses a hand restart. Two quiet
firings in a row end its start loop but never close it; it then closes on
the same recovery evidence. Only an IBC logout or refused login hands it to
the logged-out remedy; after the loop has ended that is a new outage, its
start moved to that observation, and its own first page skips the ten-minute
grace and the escalation delay, as does its retry at the next firing if a send
fails (restart windows, maintenance holds and the paging policy's quiet routing
still hold it). Only the grace and delay counted from the hand-over itself are
waived: any restart window the outage runs into (open at the hand-over, opening
before the page goes, or opening after it), or a reset night's end, brings the
ten minutes back from its end (a hand-over at 23:50 inside the nightly restart
window pages at 00:40, and a reminder of an evening hand-over that falls due
inside that window also waits until 00:40), and a scheduled
IBKR window open at the hand-over or opening later brings the escalation delay
back from its end, for Pushover's reminders too when the hand-over already
paged it. Adapter process sampling and sampling
incidents are not part of this check. The only state-file key added is `ibkr_unreachable` (above). Previous-build
state loads normally: obsolete notice and adapter-loss fields are ignored, while the Gateway outage,
delivery records, clocks and receipt-specific cancellations remain usable.

## Alert class index

Each reporter alert has a class here; its existing “What can go wrong” row
below or in the linked chapter remains the remedy. Severity (urgent or routine)
is separate from class. Capital-safety keeps its existing delivery severity.
Unknown new alert kinds conservatively use capital-safety until classified.
The manual audit requires one classified row here for every alert title.
The outside Healthchecks heartbeat is capital-safety.

| Alert text | Paging class |
| --- | --- |
| `<account>: reconciliation <classification> (<id>)` | Class: capital-safety |
| `<account>: order refused (<reason>)` | Class: capital-safety |
| `<account>: no recorded mark for <instrument>` | Class: capital-safety |
| `<account>: sale of <instrument> withheld (<reason>)` | Class: capital-safety |
| `<account>: engine <state> (<reason>)` | Class: capital-safety |
| `<account>: order <id> rejected, two orders in a row; Boost buys stopped` | Class: capital-safety |
| `<account>: order <id> rejected: another rejection while Boost's buys are stopped (<nth> since the stop)` | Class: capital-safety |
| `<account>: decision withheld (<reason>)` | Class: capital-safety |
| `<account>: no engine heartbeat` | Class: capital-safety |
| `<account>: the reporter cannot read the journal` | Class: capital-safety |
| `<account>: the orders in the journal cannot be read` (on the dashboard only) | Class: capital-safety |
| `<account>: the run's settings file is missing` | Class: capital-safety |
| `<account>: the reporter cannot check the heartbeat` | Class: capital-safety |
| `<account>: the reporter cannot deliver to <channel>` | Class: capital-safety |
| `<account>: the reporter's -channel names <channel> more than once` | Class: capital-safety |
| `<account>: account changed` | Class: operational. routine; never paged |
| `<account>: daily summary <date>` | Class: capital-safety. Routine, sent only to your own ntfy server, with no paging delay. The program's rule has no entry for its kind, so it takes the default |
| `<account>: the daily summary has no channel: name your own ntfy server` | Class: capital-safety. Routine, said once, with no paging delay |
| `<account>: Flex token expiry date <problem>` | Class: operational. Routine, never paged |
| `<account>: Flex token <expires or expired> on <date>` | Class: operational. Routine weekly warning from 30 days out, urgent page from 7 days out. The weekly issue closes on escalation. Renew the token. |
| `<account>: no Flex reading began on the last trading morning (ti-flex@<account>.service)` | Class: capital-safety. Urgent, paged once per episode; the program's rule has no entry for its kind, so it takes the default |
| `<account>: the history of earlier runs is unavailable` | Class: operational |
| `<account>: a restored log looks newer than the current run` | Class: operational |
| `<account>: a log in the engine's folder repeats a key` | Class: capital-safety. Urgent; the program's rule has no entry for its kind, so it takes the default |
| `<account>: rebalance withheld (<reason>)` | Class: capital-safety |
| `<account>: <instrument> withheld this month (missing mark: <transient or final> — <detail>)` | Class: capital-safety |
| `<host>: the server's clock failed its check` | Class: capital-safety |
| `<host>: IB Gateway session used by another login` (with the instance name for a separate Gateway) | Class: capital-safety. Urgent one-shot, once per new dialog, sent to every channel at once, at any hour, and resolved immediately after delivery. It cannot wait for session-near because it resolves at once. Another login used the Gateway's username. IBC documents keeping or recovering the session against another TWS or Gateway session; the same is expected for the IBKR app and website, but is not yet confirmed by a real event. Stop using that username elsewhere. If the Gateway's logged-out page follows, the setting did not hold, and that page's remedy applies. See [server](server.md#when-another-login-takes-the-gateways-session) |
| `<host>: IB Gateway is logged out` | Class: operational |
| `<host>: IB Gateway is logged in but IBKR's servers are unreachable` | Class: operational; same Gateway incident. Do not restart the Gateway or start the adapters yourself. Read the healer journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`); inside a window wait for the healer; otherwise stop and tell the developer (give them the healer's row). The Traditional IRA's healer journal is `journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. A stand-down row (`order-busy`, `guard-unreadable`, `login-problem`, `owner-stopped`) is diagnosis only. |
| `<host>: IB Gateway: IBKR's servers treated as unreachable (login status unknown)` | Class: operational; same Gateway incident, opened by the restart count alone, or with IBC's newest login event a start line or a restarted Gateway's login screen. Do not restart the Gateway or start its adapters yourself. Read the healer journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`) for diagnosis only, then stop and tell the developer (give them the healer's row, if any). The Traditional IRA's healer journal is `journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. |
| `<instance>: sell of <instrument> incomplete after the session ending <day> (<n> shares outstanding)` | Class: capital-safety |
| `<instance>: sell of <instrument> released for sending, state unverified (latest session read ending <day>)` (on the dashboard only) | Class: capital-safety |
| `<instance>: sell of <instrument> ended <how>, <n> shares still held` | Class: capital-safety |
| `<instance>: sell of <instrument> ended <how>, <n> shares unsold at its end; a later rebalance has since been decided` | Class: capital-safety |
| `<instance>: sell of <instrument> ended <how>, <n> shares unsold at its end; a later decision's session cannot be told` | Class: capital-safety |
| `<instance>: sell of <instrument> held back, <n> of its <m> shares counted as already being sold` | Class: capital-safety |
| `<account>: operator clearance <input> refused` | Class: capital-safety |
| `<account>: operator clearance <input> not read` | Class: capital-safety |
| `<account>: venue report <input> not read` | Class: capital-safety |
| `<account>: order <client order ID> retired (<reason>)` | Class: capital-safety |
| `<account>: order <client order ID> acknowledged` | Class: capital-safety |
| `<account>: order <client order ID> not acknowledged` | Class: capital-safety |
| `<host>: IB Gateway reset wait` | Class: operational |
| `<account>: margin cushion <level>` | Class: capital-safety |
| `<account>: broker snapshot could not read <values>` | Class: capital-safety |
| `<account>: broker snapshot record could not be read` | Class: capital-safety |
| `<account>: approval from this history is blocked, check IBKR by orderRef first` | Class: capital-safety |
| `<account>: reading after the close could not stand for the close` | Class: capital-safety |
| `<account>: sale back to 98% released for sending (<detail>)` | Class: capital-safety |
| `<account>: sale back to 98% released, not sent (<detail>)` | Class: capital-safety |
| `<account>: sale back to 98% filled <detail> of <detail> (<detail>)` | Class: capital-safety |
| `<account>: sale back to 98% failed (<detail>, <detail>)` | Class: capital-safety |
| `<account>: sale back to 98% complete after IBKR reported <detail> (<detail>)` | Class: capital-safety |
| `<account>: sale back to 98% refused, sell by hand (<detail>)` | Class: capital-safety |
| `<account>: sale of <instrument> withheld, sell by hand (<reason>)` | Class: capital-safety |
| `<account>: sale of <instrument> withheld, check IBKR before any sale (<reason>)` | Class: capital-safety |
| `<account>: sale back to 98% refused, check IBKR by orderRef first (<instrument>)` | Class: capital-safety |
| `<account>: sale of <instrument> withheld, check IBKR by orderRef first (<reason>)` | Class: capital-safety |
| `<account>: state at reporter start: <state>` | Class: capital-safety |
| `<account>: state at reporter start (approval from this history is blocked): <state>` | Class: capital-safety |
| `<host>: <unit> failed` | Class: operational; capital-safety for an engine, adapter or Gateway failure near a session |
| `<host>: <unit> failed and recovered` | Class: operational; capital-safety for an engine, adapter or Gateway failure near a session |
| `<account>: waiting for a complete IBKR reading since <time>` | Class: capital-safety |
| `<account>: delivery <name> waits for a complete IBKR reading`, or `<account>: <n> deliveries wait for a complete IBKR reading` | Class: capital-safety |
| `<account>: the reporter cannot read the adapter's incomplete-read record` | Class: operational |
| `<host>: <unit> still failing` | Class: operational; capital-safety for an engine, adapter or Gateway failure near a session |

## What they read

A run leaves one of two files, and both programs read either.

- The end-of-run journal, written when a run finishes (ADR 0017).
- The durable log a live engine streams as it works (ADR 0027). A live engine
  writes only this, so this is what you point the programs at on the server.
  Only records the engine has committed are reported; the unfinished end of a
  log from a crashed run holds nothing to trust and is ignored.

Before reporting anything the program checks the file's fingerprints, and
that every record names the same run (configuration and strategy version) as
the file's header. A file that has been edited or damaged, or that mixes
records from different runs, is refused whole, and no figure from it is
shown. The checking is the same code `journal-query` uses, so the three tools
cannot disagree about what a file holds.

Each record is then read the way `journal-query` reads it: only at a schema
version this build knows, and only if its values pass the same checks the
engine applies. That includes the configuration record that names the
account.

- A file that does not verify, a configuration that fails, or a record of
  what the engine decided (targets, orders planned or released, refusals, engine state) that
  fails, or a fresh run's approval the engine would refuse (a key left out, or
  one it does not know; one for another account or carrying the other
  strategy's state; for an IRA, one its run's records show no acceptance
  that fits), is a sign of a damaged or mismatched file. The reporter then sends an
  urgent "the reporter cannot read the journal" alert naming the problem,
  still checks the heartbeat (unless the file is missing altogether or the calendar cannot answer, and then the alert says "The heartbeat is NOT checked" and why), sends nothing else from the file, and exits
  with the error. The dashboard says "journal does not verify" when the file's fingerprints fail, and
  "journal unavailable" for any other record it cannot read. If opening or
  reading the journal fails, the reporter leaves the host directory out of
  both the alert and its incident key. If the file cannot be opened, both
  include the file name so a missing log from a later run gets its own alert.
  After an upgrade from a version that included the directory in the key,
  an opening failure still in progress can alert once more.
- An input that fails (a bar, an account snapshot, a fill) is skipped and
  counted. The log keeps inputs the engine itself refused, so stopping for one
  would silence every later alert. An account snapshot is also skipped when
  the engine would refuse it: one naming another account, or one no later
  than the last snapshot taken. A skipped input moves no figure, and the
  summary and the dashboard say "Inputs not read: N" when there are any.
- Bars are read in both forms the engines record: the Turtle engine's, and
  the Boost and momentum engines', which also carry a split- and
  dividend-adjusted price. The SPY side of the comparison grows by that
  adjusted price where the bars carry it, which is SPY with its dividends
  reinvested, and by the split-adjusted close where they do not (the older
  form), which leaves dividends out; the page and the summary say which.
  Your own account's figures never come from the adjusted price.
- The owner's deposits and withdrawals are read from the Flex reader's
  ledger (`-cash-ledger`, below; [reconciliation](reconciliation.md),
  "Deposits and withdrawals, read from IBKR"), not from the engine's log, so
  a transfer is counted once however it is also recorded.
- The reporter also reads the account adapter's
  incomplete-read record (`-incomplete-read`, below): the adapter writes it
  while a start-up or reconnect read stays without positions or cash, or a
  reading after the close, or the reconciliation owed after a start or
  reconnect, keeps being cut off. The reporter pages from it once after 60
  minutes, and at once for each delivery the record names as waiting behind
  the read (a reconciliation cut off names them from the second cut-off in a
  row), each once per episode. With an order due, the third such read in a
  row stops the adapter instead, a reconciliation cut off included (a
  reading after the close is not judged for it), and the unit-failure alert
  pages. The reporter keeps what it
  has paged in its own state file. No record is no episode, but only while
  the adapter's folder, `adapters/<instance>`, is there. A record that is
  there but cannot be read is said once ([IBKR adapter](ibkr-adapter.md),
  "What can go wrong"; ADR 0025, amended 2026-12-14), and so is a missing or
  unreachable folder, or a record in another account's folder, which is not
  read ("belongs to <x>, not <y>"), or in a folder named for the account but
  not under `adapters/` ("is not in the adapter's folder"), or at a path
  that is not plain, one that cleaning would change, such as a removable
  `..` or `.`, a doubled `/` or a trailing `/` ("is not a plain path"); none of these forgets what was paged, so
  an open episode is not cleared by a fault. The adapter's folder
  belongs to `ti-trader`, the reporter's user, and the reporter unit's
  `ProtectSystem=strict` keeps it read-only, so no access was added for it.
  The dashboard reads the same record, read-only and as the same user, for
  the line on the account's card ("The adapter's wait on the card", below).

## What triggers an alert

| Alert | Urgency | Sent once per |
| --- | --- | --- |
| An order was refused | urgent | refused order, except: a kill-switch refusal once per engagement (turning the switch off and on again is a new one), a refusal for a too-old IBKR snapshot once per stale episode, and a `pending-cash-decrease` refusal once per pending cash difference ([states-and-kill-switch](states-and-kill-switch.md)); a log written before the engine marked those first refusals alerts for every one. A `missing-mark` refusal sends a second urgent page beside it, `<account>: no recorded mark for <instrument>`; for a momentum pick the withheld-pick page (below) replaces both |
| IBKR rejected two of the account's Boost orders in a row, whatever their targets (the page names the order whose rejection made it two, even an older order rejected late, and the rejection before it), or rejected an order after that (paged as another rejection while buys are stopped, with which one since the stop it is and the two rejections that stopped buys). If approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Otherwise: the program sends no more buys for the account until you approve a fresh run (`operator approve`, adding `-clear-incident` if the run also ended in an incident). Its sells still go: Boost's exit, tried again at each decided session while due, and the margin alarm's sale back to 98%. So before any sale by hand, stop the adapter, then the engine (the kill switch is not enough: it does not stop the sale back to 98%), cancel any working program sale in IBKR's app, confirm none remains, and only then sell; start again only once your sale has filled, as a fresh run whose approval states the book as it is after your sale (`-positions ... -cash ... -currency USD`, typed right after reading the book in IBKR), or the fresh run halts on its first reading as unverifiable ([states](states-and-kill-switch.md#selling-by-hand-safely)). Find the reason in IBKR's order log first ([boost](boost.md#a-refused-or-unfilled-order-is-planned-again-re-plan)). The rule was confirmed by the owner on 2026-10-18 | urgent | each rejected order |
| A sale back to 98% was not placed because the IBKR snapshot was too old, and it opened the stale episode. If approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Otherwise: the program can still sell from the next good snapshot, so the page carries the same hand-sale steps as the row below: stop the adapter, then the engine, before any sale by hand | urgent | stale episode; the episode's later too-old refusals send nothing more |
| A sale back to 98% was not placed because IBKR's values could not be read (`broker-values-unreadable`) or IBKR lists a sell of the instrument, which may be this program's own released sale (`unknown-working-sell`, CONTAINMENT REQUIRED; from Boost rules 1.49.0 any listed sell withholds, with the account flat or short too). Its title is `sale of <instrument> withheld, sell by hand (<reason>)` for `broker-values-unreadable` and `sale of <instrument> withheld, check IBKR before any sale (<reason>)` for `unknown-working-sell`, whose holding may be flat, short or already covered, or `sale of <instrument> withheld, check IBKR by orderRef first (<reason>)` for either where approval from this history is blocked. If approval from this history is blocked, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. For `unknown-working-sell` it then drops the advice to cancel the listed sells. Otherwise the program will not try again. For `broker-values-unreadable` the page says to act by hand at IBKR now and sell back to 98%. For `unknown-working-sell` it says to sell nothing by hand yet: after the stops, cancel every listed sell (never leave one to fill) and confirm none is open, then check IBKR's open orders, executions and the current holding, recalculate, sell nothing at or below 98% of net liquidation, flat or short included, and otherwise sell by hand only the part over 98%. The page carries the steps of [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely): stop the adapter, then the engine, cancel every open order on the instrument, confirm none is open, sell, and start again as a fresh run whose approval states the book after your sale | urgent | withheld sale |
| A sale back to 98% was not placed because IBKR reported a net liquidation or mark of zero or less (`non-positive-broker-values`). Its title names the reason as the row above says, by hand or orderRef first. If approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Otherwise: it is decided again from the next positive snapshot, but until one comes nothing sells; the page carries the same hand-sale steps, so a sale you make cannot go out beside the program's | urgent | sale (the same sale withheld again at the next snapshot sends nothing more) |
| The risk gate refused the sale back to 98% itself as larger than IBKR's holding (`broker-holding`), beside the refused-order alert. Its title is `sale back to 98% refused, sell by hand (<instrument>)`, or `sale back to 98% refused, check IBKR by orderRef first (<instrument>)` where approval from this history is blocked. If approval from this history is blocked, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Otherwise: the refusal spends the attempt, so the program will not try again: sell by hand, with the same hand-sale steps | urgent | sale |
| The margin-cushion alarm changed level ([margin warning](../runbooks/margin-warning.md)). At the urgent level, if approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Otherwise: warning (check the account the same day), urgent (the program sells back to 98% once; when the latest full IBKR snapshot is too old to size the sale, the page says instead that the sale was withheld to wait for a fresh account reading, that the adapter tries one extra full snapshot at once and the next scheduled one decides if that fails, and gives the steps for a sale by hand) or clear. It names the record it was judged from, a broker snapshot or a margin reading (one every 5 minutes while the market is open). An alarm raised for want of a reading says that a full IBKR snapshot taken with the market open could not read Excess Liquidity or net liquidation, stamped at least the stale period after the latest reading's stamp (or after the run's first full snapshot when there was none), and that this time counts closed-market hours, so the gap can be far longer than the stale period. The state-at-start page names such an alarm the same way | urgent for the urgent level; routine for warning and clear | change of level |
| A full IBKR snapshot in the log lists open orders, net liquidation or, for the joint account, Excess Liquidity as unreadable ([states and kill switch](states-and-kill-switch.md), "The margin-cushion alarm"). This is a second check: the adapter is built never to send such a snapshot. Positions that could not be read page as an unverifiable reconciliation instead. An IRA has no margin alarm, so Excess Liquidity alone never pages for it | urgent | value, from the first snapshot that misses it until one that reads it; values first missed by the same snapshot share a page. When all a page names have been read the dashboard stops listing it, with no further message, and a later failure is a new page. So is a snapshot recorded late, with an earlier time, that misses a value whose page has ended: one failure can then page twice. A snapshot the reporter cannot read at all has its own page (next row). A snapshot the engine refused ends no page: from rules 1.46.0 the log marks it (refused, failed in processing, or a mark that does not read) and such a snapshot can page but never ends a page. One mark anywhere in the log whose input ID does not read means no snapshot's refusal can be ruled out, so no snapshot or close-reading page ends on that log: it repeats rather than withholds. One limit remains, for logs written before rules 1.46.0 alone, which mark no refused snapshot: there a snapshot the engine refused can end a page early if it is later and read everything |
| A broker listing after the release of an incident's sale back to 98% could name that sale without identifying it (a snapshot record that does not read, open orders declared unreadable, a row with no identified order): the operator tool then refuses approval from the log whatever follows ([restart](restart.md), "A listing that could name the sale"). The page names the record and every such sale as an orderRef to check, and is raised again only when a later listing adds a sale. It gives no stop: a running engine is unchanged by the block and only a new approval is refused, and a stop would strand the program's own protective sale. Its phone line is the blocked line. It repeats until acknowledged; once acknowledged, a channel that begins later still gets it named in the state at reporter start, whose title then reads `state at reporter start (approval from this history is blocked): <state>` | urgent | page: repeats until acknowledged |
| A broker snapshot record in the log cannot be read at all: it lists as unreadable a value the reporter does not know, is at a version it does not read, or holds figures or text that fail its checks ([states and kill switch](states-and-kill-switch.md), "The margin-cushion alarm"). It pages whichever account the record names, for the joint account and an IRA alike. A damaged log is another matter: the whole journal is refused, with its own page | urgent | run of such records, from the first until a later snapshot for the account reads. Then the dashboard stops listing it, with no further message, and the next such record is a new page. A snapshot that reads but names another account, or is no later than the last one read, leaves the page standing; a record after it that cannot be read still pages again. Nor does a snapshot the log marks as refused by the engine (from rules 1.46.0; any mark, refused, failed in processing or one that does not read) end it. One mark anywhere in the log whose input ID does not read means no snapshot's refusal can be ruled out, so no snapshot or close-reading page ends on that log: it repeats rather than withholds. The same limit as the row above, for logs written before rules 1.46.0 alone: there a snapshot the engine refused can end the page if it is later |
| A sale back to 98% was released to be sent, sized from the IBKR snapshot it names; in dry-run, released and not sent | routine | sale (its client order ID) |
| A sale back to 98% filled, in part or in full: the alert says how many shares are filled and, only while the order may still fill and nothing later in the log ends it or disputes the count, how many are left; otherwise it says to check IBKR, and no further alert may follow. Only a fill the engine read counts: one it refused sends no such message and pages as a venue report not read instead ([order lifecycle](order-lifecycle.md)) | routine | fill (its fill ID; a resent fill is not counted again) |
| IBKR canceled or refused a sale back to 98%, and the engine accepted that report. If approval from this history is blocked, a page whose count leaves shares unfilled says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Where the page says the log may mark the report refused, it gives no stop instead: if the sale is withheld, do not sell by hand; check IBKR by orderRef for the earlier sales it names, and raise it. It pages even when the log already counts the sale in full: a full count changes the page's title to "complete", never whether it is sent. The program will not try again. The page counts every accepted fill in the log, late fills included. If they complete the sale, check IBKR's executions and do not place another order. If shares remain, follow [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely) from the start. In step 5 check IBKR's executions and work out the quantity again | urgent | sale |
| The engine went Degraded or Halted | urgent, repeated until acknowledged | change of state, reason and scope; the same state coming back after another is a new alert |
| A reconciliation did not match: an unexplained difference (Degraded) or evidence that could not be compared (Halted); see [reconciliation](reconciliation.md) | urgent, repeated until acknowledged | reconciliation; the state change it caused is part of the same alert, not a second one |
| A pending cash read: only an IRA's cash differs, on a day the Flex reader has not covered; see [reconciliation](reconciliation.md), "A deposit or withdrawal you make" | urgent. More cash than the book, with the account Normal, the kill switch off and no earlier read of less cash undecided, is **for information**: sent once, then listed in the daily summary until it clears. Any other is repeated until acknowledged | pending difference; its turning Degraded is the alert above, a new one |
| A close snapshot's holdings are not the book adjusted by the fills since it (a trade the engine did not place, a fill it was never given, or a journalled fill IBKR does not show): the same reconciliation alert, its ID `close-snapshot:<snapshot ID>`, the account Degraded on the stock, or Halted when a delisting, merger or symbol change journalled since the book cannot be applied (the check is unverifiable); see [reconciliation](reconciliation.md) | urgent, repeated until acknowledged | snapshot found to differ; none when the reconciliation from the same reading already reported the same holdings and no fill or corporate action is dated between the reconciliation's reading and the snapshot's, whichever came first (a Halt is sent unless the account is already Halted for the same change) |
| A decision was withheld for missing data (bars, account snapshot, universe, the close histories of the stocks ranked) | urgent | run of the same reason |
| The same page, for a Boost session withheld as `stale-account-snapshot` because the IBKR adapter's reading after the close could not stand for the close: it adds "The adapter's reading after the close could not stand for the close (broker snapshot ...)" and every reason the snapshot states (for example an order still working at IBKR from any client, an execution since the close, a reading on a later date than the close, holdings or cash that are not the previous close's adjusted by the fills; the full list is in [market data](market-data.md), "What happens to the file"). A run's first reading that is not the book pages as an unverifiable reconciliation instead (the row above). See [paper trading](paper-trading.md), "A paper day" | urgent | run of the same reason: one page, however many sessions it covers |
| The Traditional IRA's reading after the close could not stand for the close on a day that withheld no rebalance, with the reason the broker snapshot states ([market data](market-data.md), "When a failed reading pages you"). When it withheld a rebalance, only `rebalance withheld` is sent, with the same reason. Never sent for the joint account, whose withheld session pages (the row above) | urgent, once, no reminder | run of failed readings, whatever each one's reason: from the first until a later reading for the account stands for the close, which sends no message. A reading the log marks as refused by the engine (from rules 1.46.0; any mark, refused, failed in processing or one that does not read) ends nothing, though it stands for the close. One mark anywhere in the log whose input ID does not read means no snapshot's refusal can be ruled out, so no snapshot or close-reading page ends on that log: it repeats rather than withholds. A run of failed readings that began with a withheld rebalance has no close-reading page to keep standing, so a later reading that stands for the close ends it even when it is marked or such a mark is in the log, and the next failed reading on a day with no decision pages again. In a log written before rules 1.46.0, which marks no refused snapshot, a refused later one can end the run early. A fresh run's first failed reading pages again |
| Boost had no SPY bar for a session. The page names the first missing session and says Boost skipped it and traded nothing, and decides again at the next session with a bar, its readings computed over the closes it has (the missing close is not filled in). Check the daily data job ([market data](market-data.md)); the run carries on by itself ([boost](boost.md#a-session-with-no-spy-bar)) | urgent | the gap: one page however many sessions in a row are missing; a later gap pages again |
| A momentum decision was withheld because no stock with a target was affordable (`all-unaffordable`; the net liquidation or prices may be wrong) | urgent | run of the same reason |
| A momentum decision was withheld because more than the configured share (20%) of the ranked stocks had no sector label (`labels-missing`; a sector-label source or its mapping may have failed, see [momentum universe](momentum-universe.md)) | urgent | run of the same reason |
| A decision was withheld for another reason (a Boost session) | routine | run of the same reason |
| A momentum account's month-end decision was withheld, whatever the reason: this replaces the momentum rows above (it skips the whole month, so it is always paged; see "What pages for an IRA") | urgent, repeated until acknowledged | withheld month and reason |
| A momentum pick has no mark: `<account>: <instrument> withheld this month (missing mark: <transient\|final> …)`, with the adapter's recorded detail | urgent, repeated until acknowledged | account, decision month and instrument |
| A momentum rebalance's sell is still incomplete at a session after its release | urgent | order and session |
| A momentum rebalance's sell ended without filling in full: cancelled or rejected by IBKR, part-filled and then ended, or retired as never sent. Never for a sell that filled in full, one your `operator rebalance-cleared` ended, or a dry-run's own cancel. A page not yet delivered when the account's next month-end rebalance (a decision of a later session than the sell's own; the same rebalance's withheld-picks copy does not count) is decided is still sent, once, saying that a later rebalance has since been decided and that the share count is as of the sell's end. When a later decision's session cannot be compared with the sell's own, the page and the card say a later decision may already have sold the shares, that the count is as of the sell's end, and to check IBKR first | urgent | order: once |
| A momentum exit or reduction was skipped or cut because its shares are counted as already being sold, though no order of the run is known to be working: a sell placed by hand that IBKR lists, or one you cleared that IBKR never reported ended | urgent, repeated until acknowledged | order: one per month and instrument |
| An order to be sent was not acknowledged by IBKR within `-ack-within` of its commit ([order lifecycle](order-lifecycle.md)). A report that the engine reads counts as the acknowledgement. In a Boost run a fill is read by the risk gate's own rule, so a fill that names the order and fits it (part or whole, even one that arrives after IBKR canceled the order) acknowledges it, and a fill the gate refuses (past the order's size, for another account or side, or a fill number reused for a different execution) does not. A refused fill is paged at once as a report the engine did not read (two rows down), so an order that is then never acknowledged gets both pages | urgent | order (its client order ID) |
| An order already alerted as unacknowledged has since been acknowledged | routine | order |
| An order the adapter never sent was retired: its day ended before it could be sent, or you retired it because IBKR could never accept it ([order lifecycle](order-lifecycle.md)) | routine, never a page: the retirement notice itself is routine. Only the Traditional IRA's plain notice says no venue received the order; Boost's, and one for a run whose strategy the reporter does not know, gives the reason code instead of the recorded detail, says the order may have reached IBKR and asks you to check IBKR open orders and executions by orderRef. If a report from IBKR in the log names the order, the notice does not say no venue received it, for either strategy, and gives the reason code, not the recorded detail: it says IBKR reported on it and to check IBKR, and that report pages as "venue report ... not read" (the row below); the notice says the report is paged separately only when it is. That corrected notice is a separate message, sent once even when the plain notice was already sent. A report from IBKR that cannot be read, names no readable client order ID, names one that matches no order released before it (the ID may be damaged), or states the client order ID twice or in another case, counts as naming every retired order released before it, so each of those gets the corrected notice (after the plain one, if that was already sent). One of those that can be read (it names an order not released before it) raises no page of its own outside a Boost dry run, so its corrected notice says the report raises no page of its own, may be the only word of it, and to check IBKR before acting. A momentum sell retired with shares unsold also gets the sell-ended page (the row above for a sell that ended without filling in full) | order, and the corrected notice once more per order; it also answers an earlier unacknowledged-order page for it |
| A report from IBKR in the log that the engine did not read: it does not validate, is at a version this build does not read (its client order ID may then be unknown, so the alert names the report itself), does not match the order it names, or is marked in the log as refused, such as one that gives the order an IBKR order ID another order already carries ([order lifecycle](order-lifecycle.md)); in a Boost run, also every fill the engine refused, whether or not its order is acknowledged yet, once per fill, and every status report on an order you cleared as never sent or a dry run released, even one that matches the order, and, in a dry run, any report or fill. In every run, any report or fill recorded after its order was retired as never sent, whether or not it matches the order: IBKR received that order after all. If the report names Boost's automatic sale back to 98% released for sending, the warning tells you to check the order and its executions at IBKR before any sale by hand; if the log already shows that sale filled in full, it says instead that the risk is more shares sold than planned, not an unfilled sale | urgent | that report (its input ID) |
| No sign of life from the engine | urgent | silence, keyed by the last activity |
| The reporter cannot read the journal (its text says "The heartbeat is NOT checked" and why, whenever liveness is unmonitored) | urgent | account and problem |
| The run's settings file (`run.env`) is missing or empty although the account has run: the reporter cannot tell which log to read | urgent | account and sign of the run |
| The reporter cannot check the heartbeat (the calendar does not cover the span) | urgent | account and problem |
| The reporter set one delivery channel aside (its secret is empty or malformed, or its name is unknown); sent on the channels that still work | urgent | account, channel and problem |
| "state at reporter start": a channel began with this reporter after the log's earlier events (a new or lost state file, or a channel just named), or a start time reset after a clock step or a restored state file, and something is in force. The page names the engine state when Degraded or Halted, with its scope (an incident a fresh run's approval carried in force included; the engine applies only the approval recorded straight after the run's configuration, which opens the log, so an approval anywhere else in the log, which it refuses, changes nothing here, nor the state any other page's advice names, nor the dashboard's, nor Boost's count of rejections and the orders a clearance may name; an IRA's approval counts only once its run has recorded that it accepted that approval (`strategy.run.approval-accepted`, naming the approval, its place in the log and the account), since the log keeps an approval the run refused with no mark of the refusal; so when the IRA approval straight after the configuration has no such record that fits it exactly, whether its state (perhaps Halted) is in force is unknown, and the reporter refuses the journal as unreadable rather than show the account Normal. It does the same when such a record cannot be read (for example one written by a newer engine than the installed reporter, or one that states a key twice or in another case, such as `Account_ID` for `account_id`, at any depth: the reporter reads it with the restart readers' decoder, so it applies their exact-key check), names that approval at another place in the log or for another account, names an approval for another account or one with no IRA state, states another rebalance in progress than the approval does, was caused by an input other than the approval it names (its `causation_id` is not that approval's ID), or accepts an approval whose recorded configuration hash is not the configuration's (the two hashes compared as recorded, never recomputed); when such a record is not among the decisions the run made on that approval (one recorded as an input, or one after a later input); when the log holds a second such record; when a Boost account's approval straight after its configuration is for another account or carries IRA state; and when a Boost account's log holds such a record at all, since only an IRA run makes one: the engine refuses each of these too), Boost's stopped buys (with the orders, and whether the boost is on, as soon as the second rejection is reported), the kill switch when engaged (for the joint account, every order refused but the one sale back to 98%; for an IRA, every order refused, with no exception, since that sale is the margin account's alone), every pending cash read, the margin-cushion alarm when not clear, and each open alert that follows it; each open alert is then sent marked "state at reporter start" and repeats as usual until acknowledged, except one for information, which is sent once (see "The delivery rules") | urgent | channel: once, when the channel begins |
| "the daily summary has no channel: name your own ntfy server": `-summary` is set but no ntfy server of your own takes the summary (see "The delivery rules") | routine | account: once, until your own server takes the summary; again if it is later left out or set aside |
| The server's clock failed its check (the reporter runs `clock-check.sh` with `-clock-check`, after the other alerts of each firing). The page gives the measured skew, or says none was measured, and the remedy ([server](server.md), "The clock"). Sent after two failed checks in a row, or on the first if the reporter cannot use or save the count; once it has reached any channel, the next firing sends it to the channels it missed without waiting for the count. A page whose delivery cannot be saved may repeat | urgent | the host: one page for the whole server, whichever account's reporter saw it; a passing check resolves it, and the next failure after that is another alert |
| [Flex token expiry](reconciliation.md#flex-token-expiry) for Boost or the Traditional IRA | routine for a missing or invalid date or within 30 days, urgent within 7 days and after expiry | account and date, weekly while routine and once when urgent. The urgent alert closes the weekly issue for that date as escalated. A missing or invalid date gets one notice per problem |
| No Flex reading began ([reconciliation](reconciliation.md), "When no reading ran") by 09:00 New York on the last trading day, for Boost or the Traditional IRA, checked at every firing; a status file missing, unreadable or not as the reader writes it pages at any firing, whatever the day or hour, and a page still open stays open over a weekend or holiday | urgent | account: once while no reading begins; resolved once one has begun, and a later trading morning with none is a new alert |
| The daily summary (if asked for) | routine | account and day, once that day's session has closed in the log; never for a warm-up day before the run's declared start |

The table leaves out the alerts about the server and about the reporter's own
reading: a failed unit, a Gateway logged out or unreachable or used by another
login, an incomplete IBKR reading, an earlier run's log missing or restored
with the wrong time, and a changed account. Each is in the "Alert class index",
above, and "Which chapter explains each alert", below.

A sale back to 98% withheld for any other reason sends none of these
alerts: `nothing-to-sell` has nothing to do, and a lapse (`lapsed`) goes in
the daily summary. A sale the gate refused alerts as a refused order (and,
refused as `broker-holding`, with the "sell by hand" page above), and one
IBKR never reported on alerts as an order not acknowledged. The sale alerts
read the records the engine already writes: the planned sale, its release, the
fills and IBKR's reports on it. If the engine could not read a report or
marked it as refused, you get the venue report warning even when the
details match the released order. A cancellation the engine refused raises
no sale failure alert where the reporter reads the journal's verdicts; the
envelope-only reading, which trusts no mark (below), pages it with no
remaining quantity. A refused fill adds nothing to the share count, so a later
cancellation the engine accepts still triggers the failure alert if the
sale is incomplete.

The page keeps the time of IBKR's report and counts each accepted fill
once through the end of the journal the reporter read. When the count
is certain, the page says how many shares the engine counted. If a fill
has no verdict or the quantities cannot be reconciled, the page gives
only the quantity the reader could verify and warns that the engine may
have counted more. A fill recorded after delivery can make the count
stale. A channel that already received the page does not get a revised copy.

If a fill cannot be read or names no order this log released, check the
executions at IBKR for **every sale back to 98% already released in
that log**. A damaged ID may hide a sale's ID, even if it matches a
planned buy that was never released or an order carried over from the
previous run. An approval alone never proves that this run released an
order. Each affected cancellation or failure page warns that the quantities
cannot be reconciled and gives no remaining quantity. The same warning
applies to an individual sale if a fill uses different quantity units,
exceeds the shares left or reuses a counted fill ID for a different
execution. An identical resend counts only once. If the log shows the
sale complete despite a warning about
a fill that would exceed the shares left, verify the executions at IBKR and
do not place another order. A count the log itself disputes (a fill ID
reused for a different execution, or a fill with no engine verdict) is
never read as complete: the page keeps the failed title and the hand-sale
steps, and a cancellation after such a count still raises it. A resend under
a counted fill ID that states another account is such a reused fill ID.

A fill the engine refused that names a released sale, or a fill naming
another account, is evidence those shares may have sold even though the log
counts none of them: the page warns that the quantities cannot be reconciled
and gives no remaining quantity. A fill ID belongs to the account, not to one
order. If the engine counted a fill or its verdict is unknown, a later
report of that fill ID under another order puts both sales in doubt and
adds no shares to the count. This applies even if the first fill was
marked as refused in a log read without the journal's verdicts.

If the approval carried over the incident's own sale back to 98%, check
IBKR's executions of that sale before any hand sale. A late fill of that
order in the new log sends no "sale back to 98% filled" message of its own
and the earlier run's failed-sale page could not count it.

A terminal report that the engine refused or could not read leaves the
sale it may be about in doubt. So does a report that contradicts the
terms of the release, even after an earlier report ended that sale.
The same ID check applies to terminal reports as to fills. If this log
never released the order, every sale already released is in doubt.

Each "sale back to 98% filled" message gives the remaining quantity only
while the order may still fill and the count is reconciled. Once IBKR
ends the order or the count is in doubt, the message says to check IBKR.
A message for an earlier fill includes any later fills in the log when
it gives the remaining quantity.

Without the journal's verdicts, the envelope-only reader treats a marked
fill as undecided, so it never calls that sale complete. The mark must
be readable, match the input's ID and type, and follow it in the same
group. Only known decisions may come between the input and the mark.
Every new input starts a group, including a broker snapshot or session close.
A mark the reader cannot place leaves every input in doubt. The reader
never takes a mark as proof the engine counted nothing. A cancellation under
any mark, a refusal included, still raises the sale failure, with no
remaining quantity, and instead of "will not try the sale again" it says the
sale may still be working or be made again under a new order reference, so
check IBKR's open orders first.

A refused report still matters at IBKR. The sale may have ended with
shares unsold, and the program never retries a failed sale. Check the
order reference, open orders and executions at IBKR. If you need to sell
by hand, follow [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely)
from the start. Recalculate in step 5 after confirming no order is working.

If the engine [counted a report before it failed](engine.md#a-report-counted-before-the-engine-failed),
the dashboard counts that verified fill or cancellation in the sale alerts.
The order history still needs investigation. A damaged mark leaves its
input and all later reports in doubt. A mark the reader cannot place in its
own input's group makes the orders unreadable, with no verdict kept: one
that names an input in another group or one no record carries, one whose
ID or type it cannot read (even one written with differently cased field
names), one that repeats a field name, one stating a field its version
does not declare (such as a refusal that also states an outcome), one
whose record names no input or another input as its cause, one beside an
input whose outcome the engine never records (such as a session close),
and a refusal record filed as an input. The reporter then refuses the log. `operator approve` either stops
earlier because the restart state cannot be read back (see
[restart](restart.md); a stated book does not clear that), or asks you to
check IBKR and state the book first (see [operator](operator.md)). The
dashboard shows the urgent
"orders in the journal cannot be read" warning naming each unresolved
sale, so no sale outcome is left out without a warning. Momentum sell
cards from such a log give no "ended" card and no share counts. Expect one
card per sell the log ever released for sending (dry-run sells excepted),
from its release on, titled "released for sending, state unverified" and
naming the latest session read (which may have closed before the sell was
released), even for a sell that filled, was cancelled or was cleared. If the log holds no session close the reader can
read, the card is still shown, with "(none read)" where the session's day
would be. These cards are on the dashboard only: the
reporter refuses the log and pages "the reporter cannot read the journal"
instead. A fill, a cancellation or `operator rebalance-cleared` does
not end these cards; they end only when the account runs from a log whose
marks are all placed (the "orders in the journal cannot be read" row).
Stop the account's adapter, then its engine, then check IBKR's open orders,
executions and position before any hand sale, and follow Selling by hand
safely from the start. Never edit the log. After a damaged
mark, a disputed late fill cannot turn a verified cancellation into a
completed sale. The dashboard keeps the cancellation, warns that the
quantities cannot be reconciled and gives no remaining quantity.

A trade the momentum engine skipped (one share costs more than its target,
or it waits for a working sell: [momentum minimum lot](momentum-minimum-lot.md))
sends no alert. The daily summary and the dashboard list the day's skipped
trades under "Trades skipped", and `journal-query orders` lists each as
`skipped` ([journal-query](journal-query.md)).

"No sign of life" is measured in NYSE sessions, not hours: the alert fires
once `-heartbeat-sessions` sessions (default 2, minimum 2) have closed since the log
file last changed. Weekends and exchange holidays close no session, so a
quiet weekend or a long holiday weekend never pages you. With the default,
an engine that stops after writing Monday's session is reported at
Wednesday's close. The calendar is the same NYSE calendar the market-data
adapter uses, and covers 2022 to 2030; outside those years the reporter
exits with an error rather than guess, and also sends an urgent "the reporter
cannot check the heartbeat" alert, once per distinct problem, so a timer run
never fails silently. The minimum is 2 because a session's close is counted
before the engine writes that session's records, so 1 would page every
trading day. A reporter running on the engine's
own machine cannot catch that machine dying, so a firing that finishes
without a fault, and finds no trading unit failed unless a
[maintenance window](#maintenance-windows) holds that failure, pings an
outside service (Healthchecks). After 20 minutes without a ping, Healthchecks
pages you through Pushover. The page names your check and no account. Most
likely an engine or adapter has been failed for 20 minutes and first paged you
`<host>: <unit> failed`; act on that page. Otherwise check the server, the
timer and the reporter. The first healthy firing clears the outside alert
([server](server.md), "The outside heartbeat").
Unless held, a unit failure goes immediately to your own ntfy server and the
alerts repository. With the default setting, Pushover gets it when a session
is near if the unit is still failed. If it recovered and the recorded
failure still has no recorded delivery, Pushover can instead get
`<host>: <unit> failed and recovered` at that time (see "Paging invariant"
above and "The reporter itself" below).

If the log cannot be read, the alert is named by the account the log names,
or by `-account`, or by the log file's name.

## Action needed or for information

Every alert is one of two classes (owner decision, 2026-12-17):

- **Action needed** is the rule. It covers everything Degraded, Halted,
  refused, withheld or stopped, the kill switch, and every alert the program
  does not know to be harmless. How often each is sent is in the next
  section.
- **For information** is an alert that needs no action, where the account
  stays Normal and nothing is withheld or stopped. It is sent **once** and
  never repeated. There are three:
  - a **pending cash read** (`reconciliation pending-cash-read`) that found
    **more** cash than the book, while the account is Normal, the kill
    switch is off and no earlier read that found less cash is undecided.
    With less cash every buy waits until that read is decided, and with the
    account already Degraded or Halted, or the kill switch engaged, something
    is stopped: the same title is then action needed, and repeats;
  - an order already alerted as unacknowledged that has since been
    acknowledged;
  - the account-changed note.

A pending cash read for information stays open until the difference is
decided. While it is open, the daily summary lists it under **"Open for
information"**, whether or not you acknowledged it; the summary has no such
section when nothing is open. You need not acknowledge it. If you do, its
GitHub issue closes at once; if you don't, the issue closes when the
difference is decided. **One exception:** approving a fresh run while it is
open (stating the book you checked in IBKR) replaces it, and the new run's
log no longer holds it. The summary then stops listing it, but nothing closes
its issue: close that issue by hand on GitHub and take its `alert` label off,
or acknowledge the alert before you stop the old run, and wait for its issue to
close.
On Pushover it is one high-priority message, not an emergency. The other two
report something already over, so they are never listed as open.

"Sent once" means once on each channel. A send that failed is tried again at
the next firing, and what each channel has taken is in the state file, so a
restarted reporter does not send it again. A pending cash read that clears
before a channel could take it is not sent to that channel afterwards.

**If it gets worse, that is a new alert.** A pending cash read that turns
Degraded sends `<account>: reconciliation unexplained (<id>)` at once, with a
key of its own, repeated until you acknowledge it. Neither the earlier send
nor your acknowledgement of the first one holds it back.

## Repeated until you acknowledge it

A Degraded, Halted, reconciliation, withheld momentum rebalance, withheld-pick or held-back-sell alert that needs action (the section above) is sent again, on every channel,
each `-repeat-interval` (default 30 minutes, your setting under ADR 0019),
for as long as you have not acknowledged it, overnight and at weekends too
(below, "When the reporter runs"). A Gateway outage, and a failed engine,
adapter, reporter or Gateway, is instead reminded at most hourly until it is
over ("Paging invariant", above). A Flex expiry warning repeats weekly until
the urgent stage or a new date replaces it. Every other alert is sent once. ADR 0019
asks for "a fixed interval" and leaves its length to you; 30 minutes is the
program's default and the server's setting, not a recorded decision of yours.
Change it with `-repeat-interval` in the unit if you want another.

The alert's text ends with its **alert key**. You acknowledge it by recording
an `operator.alert.acknowledged` input naming that key, which the engine
writes to the log like any other input; the reporter reads it there and
stops repeating that alert. Acknowledging changes no state: the account stays
Degraded or Halted until recovery (`docs/runbooks/halted-account.md`, and
`docs/runbooks/reconciliation.md` for a reconciliation).
Record it on the server with `operator acknowledge` and the full key
([operator](operator.md), "Acknowledging an alert"). A key that carries an
account number reads `[redacted]` on ntfy and Pushover, so read such a key on
the server, never from the phone ("Account numbers on the phone", below). The engine
journals it only when it takes its next input from the adapter, so with the
engine stopped the repeats continue until it runs; the reporter's first run
after that sends the alert no more.

Only an acknowledgement for the account counts. One recorded for another
account has no effect, so the alert keeps coming until an acknowledgement for
this account is in the log. One the engine refuses (its time is more than five
minutes ahead of the engine's clock, or it cannot be read) is never recorded;
you see a `.refused` note saying why in the engine's notes folder beside its inbox (`operator-notes`) and
on the engine's output (`journalctl -u ti-engine@<instance>`). Record the
acknowledgement again with the right account and the current time.

On both channels, ntfy and Pushover, repeats come every `-repeat-interval` (default 30 minutes). On Pushover, each repeat is a **new emergency message**:
until the acknowledgement is recorded in the journal you will get one more
page, every `-repeat-interval`, and each page, if you do not acknowledge it in
the Pushover app, itself repeats on your phone every 60 seconds for 30 minutes
(the page's `retry` and `expire`, below). Acknowledging a page in the Pushover
app stops that message's own ringing only; it does not stop the reporter's
repeats, which follow the log. Once the journal records the acknowledgement, no
further message is sent, and the ones already sent expire on their own.

A repeat is timed per channel from when that channel last took the alert, and
recorded in the state file with how many repeats that channel has taken. A
state file written by an earlier reporter has no send times, so its
unacknowledged alerts repeat once at the next run.

## When an incident ends

The heartbeat is to hold its ping while a capital-safety incident is open
(the broader rule under "Maintenance windows" below, not built yet). For that,
the reporter has a lifecycle fold that says, for each alert it builds from the
current run's log, whether its incident is still open. It is not wired to the
heartbeat yet, and it changes no delivery, repeat or dashboard behaviour.

Each alert carries a lifecycle class, and the fold reads it so:

- **Unlisted** (no class set, or a class the fold does not name): open. It
  fails closed. Every alert not named below is unlisted for now, so it is open.
- **Own end**: open until the reporter reads the family's own ending record.
  An acknowledgement never ends it. A margin-cushion alarm is of this class:
  it ends when the account's next margin-alarm record comes; a `clear` record
  is a notice; another account's record ends nothing and is itself open.
- **Own end or acknowledgement**: as own end, and also ended by an
  acknowledgement (below), so you can end a held ping without selling shares.
  - A Boost withheld or missing-data run ends on a later Boost decision with
    outcome decided for the account, of a later session than the run's
    start; that decision ends every earlier run. A run withheld for
    `insufficient-trend-history` is routine while the history fills and is a
    notice, never open. Every other reason is open, including any added later.
  - A pending cash read for information ends when a result for its own input
    decides it.
  - A momentum sell that ended unsold ends when a later rebalance session is
    decided (the same rule that marks its page history). Its record's
    position is not carried yet, so for now no acknowledgement ends it.
- **Acknowledgement**: no record ends it. An order refused, no recorded mark,
  a sale withheld for a stale snapshot, an order rejected while Boost buys are
  stopped or a replan withheld, a sale refused or to be done by hand, and a
  failed sale back to 98% are of this class. Open until you acknowledge it.
  A failed sale whose log shows it complete after IBKR reported is a notice.
- **Repeat**: a repeating alert, to be open until you acknowledge it. No
  alert is of this class yet, so repeating alerts are unlisted and stay open
  (fail closed).
- **Standing**: to be open while the state at start names it, never ended by
  an acknowledgement. No alert is of this class yet, so such alerts are
  unlisted and stay open (fail closed).
- **Notice** and **operational**: never open.

An acknowledgement ends an incident only when it is an
`operator.alert.acknowledged` for the alert's own account, names the alert's
key, and is recorded in the log after the record that opened the incident. An
acknowledgement recorded before the incident does not end it, and one for an
alert whose opening record the reporter cannot place ends nothing. The fold
reads the acknowledgement records itself, so this does not depend on the
dashboard's "Acknowledged" flag, which some alerts never get. An
acknowledgement the reporter cannot read is an error: no ping.

Stated limits:

- A fresh run's log starts clean. An incident raised in an earlier run's log
  is not seen; the approval the engine applied ended it, except Degraded or
  Halted, which the state at start carries forward.
- A sale back to 98% released for sending (`sale-sent:`) is unlisted for now,
  so it stays open. Once classed it stays open until the log shows it
  complete or its successor (a failed or refused sale) is raised, or until you
  acknowledge it. Retiring the sale does not end it: acknowledge its
  `sale-sent:` key.
- In a log written before target-weight rules 1.46.0 the engine left no
  refusal mark on a broker snapshot, so there a refused later snapshot still
  ends the snapshot pages.

## When the reporter runs

The reporter checks the log only when it runs. On the server
`ti-reporter@boost.timer` runs it **every 5 minutes, around the clock, seven
days a week** (New York time). So, at any hour:

- an alert is sent at most 5 minutes after the engine writes its record;
- a repeat comes every 30 minutes (a multiple of 5, so on time);
- an order IBKR has not acknowledged within `-ack-within` (10 minutes) of
  its commit is reported at most 5 minutes after that, so within 15 minutes;
- the daily summary goes at the first run after the log records that day's
  session closed (a warm-up day before the run's declared start gets none).

A capital-safety alert that arises overnight or at a weekend (a reconciliation
at the reconnect after the Gateway's nightly restart, a lost heartbeat, a
refused journal) pages you then. If it is one that repeats (the section
above; a reconciliation that needs action does, a lost heartbeat and a refused journal do not),
**its repeats continue overnight, every 30 minutes, until you acknowledge
it**. An operational one, such as a failed unit, reaches Pushover only when a
session is near, with the default setting. To stop a repeating alert, run
[`operator acknowledge`](operator.md#acknowledging-an-alert) with its full key.
If the phone shows `[redacted]`, [find the full key on the server](#account-numbers-on-the-phone).
Acknowledging changes no state. If you want quiet hours, that is your
decision to make: narrow the timer's `OnCalendar=` and record the choice
here. A run that takes more than 4 minutes is stopped, so the next firing is
never skipped; each delivery is saved as it is made, so a run stopped
between a channel taking an alert and the save sends that one alert again on
that one channel (delivery is at-least-once: ntfy and Pushover post it twice); every other alert is not sent again. `TestTheTimerMakesTheRepeatAndAcknowledgementBoundsTrue`
(`cmd/reporter`) checks that the timer runs around the clock, that its
period divides the repeat interval and is at most half the acknowledgement
bound, and that a run is stopped before the next firing.

## Maintenance windows

Installing a new program on the server replaces files the reporter runs from
at 5-minute marks, and a unit can fail for a moment because of it. A
**maintenance window** briefly quiets operational failures during an install.
You normally never open one. `sudo ti-release <tag>`
opens one for its own run and closes it ([server](server.md), "Installing a
release"). To open one by hand, `sudo ti-maintenance start 10m` (15 minutes
if you give no length; 30 at most), `sudo ti-maintenance end` to close it,
`ti-maintenance status` to see it. `start` refuses while a window is open (it
says which); `start --replace` replaces it. A window ends by itself at its expiry even
if nobody closes it; no window can last more than 30 minutes.

**Capital-safety takes precedence over maintenance.** Capital-safety alerts
page immediately. While a session is [near](#paging-invariant), that includes
a failed engine, adapter or Gateway service. The unit's failure hook pages
immediately, the periodic check delivers any missed page, and a new channel's
state-at-start page names the failed unit. If a session becomes near during
the window, the first check that still finds the unit failed releases the hold
and pages. A release drops every hold the window recorded for that unit and
marks none of their runs as handled, so the failure pages and is reminded like
any other; a failure hook that pages drops the unit's holds the same way. A
hook with no working channel keeps them for the next check. A drop the hook
cannot save never stops its page: the page says the unit-failure record could
not be saved, and the hook then fails. Neither does the record's lock. The
Pushover title of a page or reminder started after a failed save of the record
in the same firing starts "Reporter state not saved." (with the unit's
instruction kept). This is checked before each channel, for failure and
recovery pages alike, so if a save fails while a page is going out, the copies
its later channels get are marked too. Reminders keep their own rule below.

The reporter saves a unit's recovery before closing its incident, every
time it tries the close: a recovery it marked earlier counts only once a
save, including the flush of the state folder, succeeds in the check that
closes. If that save fails, it leaves the close pending and tries to save
the recovery once more. The firing still fails without a heartbeat ping, even for a job that
gets no reminders. Other pages due in that check still go out with the
warning. Once the recovery is on disk, a distinct failure pages afresh
even if the reporter could not save the result of closing the old incident.
It may try that close again. If no write succeeds, the old incident stays
open and a later failure can still look like part of it. Check the unit
and the reporter's journal until the reporter can save again.

The hook and the periodic check each wait at most 10 seconds for the lock of
`unit-failures.json` (`unit-failures.json.lock`). The short wait leaves time
for delivery within both units' start timeouts.

These estimates assume the usual case of at most one outstanding Pushover
receipt per failure. A periodic firing tries each pending cancellation for
that failure once, for up to 30 seconds, either before its journal reads or
after the page. This includes one just requested by a scheduled IBKR
maintenance window. It also runs up to two journal
commands of up to 15 seconds each (the run's own output, then systemd's lines
for a run with none), without waiting for a late line, and spends up to 30
seconds on each channel in turn. The hook allows four journal reads of up to
15 seconds each and about 3 seconds of re-reads while it waits for the run's
own late line, up to 30 seconds per channel in turn and up to 30 seconds for
one Pushover cancellation, either before the reads or after the page
([server](server.md), "A failed unit"). A restored record can hold several
receipts for one failure. Both the firing and the hook process each eligible
receipt in turn while Pushover is available. Each request can take up to
30 seconds, so cancellation can take longer than the estimate.

The periodic check keeps the time it read a trading unit's failure before
waiting for the lock. That time orders failed runs and determines whether
a later systemd sample can resolve the failure. For a job first checked
under the lock, the escalation delay starts when systemd reports the
failure. Time spent checking earlier units does not count toward it.

Under the lock, the reporter checks receipt expiry when it opens the
record and again at recovery, including its own recovery. It rechecks
the route after cancellations and journal reads, just before delivery.
It dates Pushover receipts at delivery and starts each channel's first
reminder interval at that channel's delivery. If a scheduled IBKR interruption
ends during the lock wait, the check applies the usual
[escalation rules](#paging-invariant) from the end of the interruption.
It leaves an emergency the hook sent after the interruption ringing.
When a page or reminder detects a quiet window, the reporter tries to save
new cancellation requests for operational emergencies before attempting
them. Saved requests still pending carry over even if the window ends.
If the save fails on a page's first route, the reporter tries no pending
cancellation for that alert in that step, including requests from earlier
firings. It still delivers every due page and reports the failed save.
Until a later save in the same firing succeeds, the reporter can rely only
on its in-memory copy of new requests. If none is saved, a later firing
must see the quiet window again to queue them for that interruption.
The route is not checked again between one channel's delivery and the next.
If an escalation deadline or the start of the session passes while an earlier
channel delivers, the next firing sends the page to the channel that missed
it, as for a deadline that passes between firings. If a quiet window starts
during delivery, the operational emergency is cancelled at the next routing
decision that observes the window. That can be a reminder in the same firing.
A window that ends before any routing decision observes it leaves nothing to
cancel.
A reminder gives the time the reporter read the failure as its "as of" time.

If the lock is unavailable, the unrecorded page skips cancellation and the
wait for a late line. It gives the time of the failure reading and uses
up to the same two journal commands of up to 15 seconds each. A healthy
holder keeps the lock through its own sends and journal reads, so
ordinary contention with a slow holder can produce a duplicate, unrecorded
page; that is accepted, as a repeated page is better than a missed one. If
the lock cannot be opened, or another holder keeps it past those 10 seconds,
the failed unit is paged anyway (the wait tries the lock every 50
milliseconds, cuts its last pause to the time left and makes exactly one
final try after it, at the end of the 10 seconds give or take the system's
scheduling delay; if that try fails it gives up, with no further pause or
try, so a holder that lets go later is not waited for): on every channel,
routed as
if a session were near, never held (with no record there is nowhere to keep a
hold), and its full text says the page could not be recorded, so it may repeat
and no all-clear may follow. Pushover, which sends no body, says it too: its
page's what to do ends "Not recorded (the unit-failure record's lock could not
be got): it may repeat and no all-clear may follow; acknowledge it by hand.",
and what to do is never cut, so a page delivered only through Pushover still
tells you to acknowledge it by hand. The record file is left as it was, and nothing
else is written. The hook or the periodic check then fails with the lock's
error. systemd never runs that hook invocation again. The reporter's next
periodic firing, if it gets the lock, handles failed units normally through the
record: the trading units and the resolve-only jobs it samples still failed. If
it also cannot get the lock, it pages unrecorded only the failed engine,
adapter or Gateway it samples. A firing that cannot get the lock pages each
such unit once, even one listed twice, and names a run systemd gave no ID for
by the time of the page, so two such failures are separate incidents. It
neither resolves anything nor pages the data jobs until a later firing gets
the lock. A `unit-failures.json` that cannot be read under the lock (damaged,
not the record's format, or not a regular file: a FIFO or device in its
place is opened without blocking and refused, so it cannot hold the page) is
treated the same way: the hook and the
periodic check page the failed unit unrecorded, the page says the record
could not be read (on Pushover, its what to do ends "Not recorded (the
unit-failure record could not be read): it may repeat and no all-clear may
follow; acknowledge it by hand, and see alerts-and-dashboard.md,
troubleshooting."), the file is left as it is (moved aside by you if it is
damaged, or left in place while you fix access; see the troubleshooting row "the state file is unreadable"), and the hook or the
check then fails with the read's error. While the record cannot be read,
every reporter firing (each account's reporter, about every five minutes)
tries the unrecorded page again on every channel, Pushover included at any
hour, so ntfy and Pushover notify you again each time. The alerts repository
keys its issue by the failed run, so a unit's failed run keeps one issue
rather than one per firing. But every unit a timer runs again (the reporter
itself, and every timer-run job the hook pages) fails as a new run each time,
and a failed run systemd named no invocation for is named by the time of its
page: each of those can open a new issue at every failing run, as often as its
timer fires (every minute for `ti-network-watchdog`, about every five minutes
for the reporter), until the record is readable. Making the record readable again (moving it
aside, or fixing its access) ends this unrecorded delivery; a unit that is
still failed is then paged and reminded through the record as usual. Every
firing that has otherwise finished without a fault also resolves the
reporter's own earlier failures under the lock, and waits at most those 10
seconds for it. If the lock is held past that wait, cannot be opened, or the
record cannot be read, the firing fails without resolving anything and sends
no heartbeat ping; its failure is paged by its own hook, and a later firing
that gets the lock resolves. The firing does not succeed with the recovery
unrecorded, since that would leave the failure open and the reporter's next
failure would be taken for the same one and not paged. A
held failure systemd named no run for never marks a later unnamed failure
handled when it recovers, so that failure still pages. A late hook for a run the window held may then page once more after
the unit recovers: a repeated page, never one silently dropped.

**The outside heartbeat.** With or without a window, a firing that finished
without a fault pings unless it found a trading unit failed whose failure the
window does not hold, or the unit-failure record shows a failure recorded
during the firing ("The unit record at the ping", below). A capital-safety unit failure is never held, so it stops
the ping; an otherwise clean firing with only held operational failures still
pings. One firing judges whether a session is near once: from the moment it
asks systemd for the units at its start, and it also counts as near when the
clock is near as it begins to deliver. It uses that one answer for the
state-at-start page, every hold, the unit check's routes (Pushover included)
and its Pushover receipts, and the ping, which also counts as near when the
clock is near at the ping, so a firing that runs across 05:30
or 16:00 New York time never both pages a failure and pings, and a failure it classified capital-safety still reaches
Pushover if the delivery comes after 16:00. The ping's own check is the one
place a hold can end inside a firing: it is taken after the clock wait
("The clock at the ping", below), with the clock read then, so a failure the
firing held before 05:30, or inside a window that expires during the wait,
stops the ping once the wait crosses 05:30 or the window's end. That firing
does not then send the held page; the next firing judges the failure afresh,
as at the window's close ("What happens when it closes", below). The unit check also counts as
near when the clock, read under the unit-state lock at each unit's decision,
is near, and that decision routes the unit's page as well as its hold: an
engine, adapter or Gateway failure classified capital-safety when the session
becomes near (05:30 ET) reaches Pushover in the same firing, even when the
firing began before 05:30. A reporter or data-job failure decided at 05:31
stays operational and is held during maintenance.

The failure hook decides the explicit maintenance hold under the unit-state
lock, before any journal read. If a session is near at the hook's first
reading or at that decision, it counts as near for the rest of the hook.
When paging its own run, the hook waits under the lock for the run's late
journal line ([server](server.md), "A failed unit") and routes the page
again with the clock read after the wait. For a reminder of that same run,
the hook reads the clock again after the page and any new cancellations.
Each route can also find the session near at its own reading. For an
operational failure, each checks the scheduled IBKR window and Pushover
deadline at that time. If a quiet window closes during page delivery,
a channel that took the page earlier can get a due reminder in the same hook.

If the page's route after the wait finds a quiet window, the hook requests
cancellation of the failure's operational Pushover emergencies. It tries to
save the new requests before the page and attempts each once afterwards.
If Pushover refuses, the [retry rules](#paging-invariant) apply to the saved request.
The hook never retries a cancellation it already tried before the wait. A hook
that cannot get the lock pages unrecorded, as above, with up to two journal
commands of up to 15 seconds each and no wait. A
broader rule, no ping while any capital-safety incident is open on any
account, is not built yet: today another open capital-safety alert (a Halted
account, say) does not by itself stop the ping. After the look at the unit
record below, the ping judges the hold of a failed trading unit once more,
with the clock read then: it stands only if the marker is byte for byte the
one the firing read at its start and is still open, and the session is not
near. A window replaced during the firing (a new ID, a new end, or a hand
edit of the same ID), one that ends during the look's pauses, or a crossing
of 05:30 or 16:00 New York time during them, withholds the ping with the
line `reporter: heartbeat withheld: a failed trading unit's maintenance hold
did not stand at the ping (the next firing tries again)`. Under the record's
lock the look also refuses, with the same line, a failed trading unit whose
held records carry a window end other than this firing's (an end that does
not parse included): a hold counts only under the window that made it.
Replacing or extending a window (`ti-maintenance start --replace`), or
opening a new one before a firing has seen none (two `ti-release` installs
back to back: each opens and ends its own window), while a trading unit is
failed ends the heartbeat until that unit recovers; this holds for a unit
that failed under the first window, recovered and failed again under the
second, since its old held record stays while windows stay open. If it is
still failed when the new window closes it is paged as usual and the ping
stays withheld until it recovers. Healthchecks then pages "down" about 20
minutes after the last ping. Known limit: a replacement with the same end
and a new ID is not told apart (the held record carries the end only) and
still pings.

**The clock at the ping.** The ping also waits on the host's clock
evidence, judged before the hold above, so the hold is taken with the clock
after the wait. The firing takes the host clock lock (the one the clock check
takes), trying again every 50 milliseconds for up to 50 seconds while another
reporter holds it (one check of at most 45 seconds and its write), and then
reads `host-clock.json` without blocking, at most 64 KiB, in the exact layout
the reporter writes. It pings only when the last check passed, no failure is
counted, and the check is less than 150 seconds old and not dated after the
time read once the record is in hand. A lock file removed and made again
while the firing waits is not the lock, so it counts as a lock that could not
be taken. Otherwise the firing logs one fixed line,
`reporter: heartbeat withheld: <reason> (the next firing tries again)`, and
succeeds without a ping, provided the firing got that far: a record or lock
that already fails the firing's own clock step earlier (a record it cannot
parse, a lock it cannot open, a record it cannot write, a failed resolve of
the clock alert) fails the firing with that step's error, as before, and the
ping is never reached. The withheld line covers what the ping finds that the
clock step did not fail on. The reasons are: no clock check is configured; the
host clock lock could not be taken; the host clock lock stayed busy past 50s;
no clock check is recorded; the clock record cannot be read; the clock record
is not one the reporter writes; the last clock check failed; the clock record
counts failures; the last clock check is stale; the last clock check is dated
in the future. None carries the check's output, the path or the address. A
single failed check withholds the ping. The clock alert itself normally pages
on the second failure in a row, and on the first when the reporter cannot use
or save the failure count, so the withheld ping is never the only signal of a
clock fault the reporter could not record; Healthchecks pages only after its
grace, so one withheld ping on its own pages nothing from Healthchecks, but evidence that stays bad (failing, missing, unreadable) or a lock
held past 50 seconds at every firing takes the check down. The judgement holds
when it is made, not at the moment of the request: the hold check and the
address check run after it. Known limits: the delivery bookkeeping in the
record (`keys`, `sent`, `repeats`, `baselines`) is accepted by name and not
checked; a passing check whose clock-alert resolve failed in another
reporter's firing (which fails that firing, not this one) still lets this
firing ping; and a fresh record
in a layout the reporter does not write, but which the clock check's lenient
reader accepts and rewrites cleanly without running a check (when it drops an
expired receipt or resolves the clock alert), would ping although no passing
check ran. Only the reporter writes `host-clock.json` today, so that last case
needs another writer. The 50-second wait is counted from the moment the
firing reaches the ping, not capped by what is left of the reporter unit's
4-minute start limit: on a firing that is already slow (slow phone requests,
Gateway check and summary) with the lock busy, systemd can stop the firing
during the wait. No ping is sent either way, but the firing then ends as a
failed reporter unit instead of a quiet withheld line, so you get the failed
unit's page (`<host>: ti-reporter@<instance>.service failed`) and its journal
shows the stop at the time limit, not `heartbeat withheld`. The look at the
unit record below can add up to 4.5 seconds of pauses after this judgement,
so a ping may rest on a clock check up to 154.5 seconds old against the
150-second limit (known limit); a clock step during the pauses is seen by the
next firing's clock check, five minutes later. Those 4.5 seconds count beside
the 50-second wait against the 4-minute start limit; a firing stopped (or
the host rebooted) during a pause or the one hold writes nothing and leaves
the lock free, and the stop pages as above.

**The unit record at the ping.** Just before the ping, after the clock and
the hold above, a firing that watches trading units (`-units`) looks once
more at the unit-failure record (`unit-failures.json`), under its lock. It
makes up to 10 tries at the lock, each one without waiting, 500 milliseconds
apart (at most 4.5 seconds in all, bounded by the count, not a clock), and
holds nothing between them; it never makes the lock file and never writes
the record; once it has the lock it reads at most 64 KiB without blocking
and lets the lock go before the ping is sent. A trading unit the firing
sampled healthy that has an open failure in the record (the failure hook
recorded it during the firing) withholds the ping; a unit the firing sampled
failed is left to the hold above, and its held records must carry this
firing's window end ("The outside heartbeat", above). A record the firing
saw at its unit check (it looks just before the check and just after it)
that is missing at the ping went missing during the firing and withholds the
ping; a record missing at both looks and at the ping (a healthy host that
never wrote one) is read as empty and the ping goes. A link to nothing in
the record's place cannot be read. Otherwise the ping goes. Each refusal logs
the one fixed line
`reporter: heartbeat withheld: <reason> (the next firing tries again)`, and
the firing still succeeds. The reasons are: the unit-failure lock was busy at
all 10 tries; the unit-failure lock was replaced (removed and made again,
during a pause too); the unit-failure lock could not be taken (it is
missing, or cannot be opened or locked); the unit-failure record cannot be
read (not a regular file, a link to nothing, unreadable, or not the record's
layout); the unit-failure record is larger than the ping's 64 KiB read
limit; the unit-failure record went missing during the firing; a trading
unit sampled healthy has an open failure in the unit-failure record; a
failed trading unit's maintenance hold did not stand at the ping. None names
a path, a unit or an error.
The 64 KiB limit keeps the look's hold of the lock short; a record of exactly
64 KiB is read, and one byte more is refused. The record is shared by the
Boost and IRA reporters, so a record past the limit withholds the ping of
each of them that watches trading units, at every firing until it shrinks,
and Healthchecks pages after its grace (fail closed). If you see that line,
check why `unit-failures.json` grew (an episode or receipt that is never
dropped, or another writer) and fix the cause. A page is never withheld or skipped for this look: it comes
after every delivery of the firing. The look's hold of the lock is one
stat, open and read of at most 64 KiB, and one more stat when the record is
missing; a failure hook, or a sibling reporter's unit check, all-clear or
Gateway hold bookkeeping (recording that a maintenance window held the
Gateway's outage, and closing that hold), that tries the lock during it
meets it once and retries after its usual 50-millisecond step, within its
10-second lock wait, so it is delayed by at most that step. A stalled disk would stall the hook's own read of the same record
anyway. The one exception is a hook whose last try lands on the look's hold.
That happens only when another holder has kept the lock for the whole
10-second wait. The wait cuts its last pause to the time left and makes
exactly one final try after it, at the end of the 10 seconds give or take
the system's scheduling delay. When that final try meets the hold, the hook
gives up instead of retrying, with no further pause or
try, so its page still goes on time but unrecorded, and may repeat
later. A sibling reporter's unit check, all-clear or Gateway hold
bookkeeping that meets the hold on its last try the same way fails its
firing, and that firing's own failure hook pages. The tries
make such a landing slightly more likely when the lock is busy, since the
one hold can come right after a long holder lets go; neither case withholds
a page. A lock busy at all 10 tries withholds only that firing's ping; the next
firing, five minutes later, tries again. Healthchecks (period 5 minutes,
grace 15 minutes) absorbs one or two withheld firings in a row, and a third
in a row can page, since the fourth firing's ping lands at about the
20-minute deadline. The Boost and IRA reporters fire at the same 5-minute
marks on the same record, so a collision can repeat; a lock held through
every try at every firing pages, as any fault that persists does. A failure recorded with a
time at or after each new sample (a clock stepped backward, or a hook whose
clock ran ahead) withholds every firing until the clock passes it: that is
fail closed by design, and the journal line names the reason. Known limits:
a record absent at both looks around the unit check, then made by any writer
after the second look (the hook, this firing's Gateway bookkeeping or
all-clear, or the sibling reporter) and removed before the ping, is read as
empty and the ping goes; when the look's next try wins the lock as another
holder lets go, ahead of a waiting hook for a unit sampled healthy, it pings
on a record that does not yet hold that hook's failure (the hook then
records and pages once, and the next firing sees the unit failed); a write
after the lock is let go, a hold the hook wrote inside a valid window,
and a hook that paged unrecorded after its 10-second lock wait all leave
nothing for this look to see, as before; and a hook failure dated before the
sample that another reporter's clock step let the unit step resolve is not
seen. A hook with no working channel is seen: it still records the failure
as an open episode (or as a later run of the one already open) before it
fails, so the look withholds the ping as for any hook that recorded.

**What the window holds.** The dashboard's header says "Maintenance until ..."
with the end time in UTC. The reporter still runs every 5 minutes and sends
the daily summary as usual. It records and holds only operational unit
failures (including the data job, missed hook pages and reminders) and
Gateway logouts. A logged-out Gateway is distinct from a failed Gateway
service. The reporter records each hold with the window's end (`held:<end of window>` in
`unit-failures.json`, `held_in_maintenance_until` in `host-gateway.json` or `host-gateway-<instance>.json`), so
you can see what a window held. The window is judged at each decision, not
once per firing: one that closes while a firing is under way holds nothing
from then on. A marker file that is there but is not a window in the one layout `ti-maintenance` writes is reported once in the reporter's output (once for each different content) and counts as no window; it is never a page and is never removed. A marker that contains a NUL byte, or that cannot be read to the end, is not trusted either and reads as no window. Both readers accept one object followed by at most one newline; a missing final newline is accepted, a second line (even a blank one) is not.

All other alerts follow their usual delivery rules. An install cannot cause
a reconciliation alert, and a cash decrease is a money signal. The reporter checks
the alert's class and the unconditional exclusions in `NeverHeld`
(`internal/report/maintenance.go`, `TestNoCapitalSafetyAlertIsHeldByAMaintenanceWindow`).

**What happens when it closes.** Nothing held is forgotten. At the first
reporter firing after the window ends, whether you ended it, `ti-release`
did, or it expired, every remaining hold is judged afresh by the normal paths. A
unit still failed pages under the normal rules and, if it supports reminders,
is reminded hourly after that or at the longer configured interval. A Gateway
still logged out pages as soon as its outage is 10
minutes old: the window never moved the outage's start, so an old outage pages
at once and a short one is given the rest of its 10 minutes. If the reporter
still cannot save the start when the window closes, the page is due at once
under the [paging rules](#paging-invariant). A unit that recovered inside
the window, or a Gateway that logged in again, resolves with
no page at all, and a recovered unit's failed run is marked handled, so a late
repeat of the same failure does not page it. That firing is at most 5 minutes
after the window closes. A window that expires because `ti-release` died, or
because you forgot it, therefore cannot hide a broken install for more than its
length plus 5 minutes.

If maintenance holds a failed run, a healthy sample taken after the hold
marks that run handled only when the run was recorded before the sample.
A run recorded at or after the sample, even one held with an earlier time,
is not marked: it keeps the incident open and still gets its reminders,
and the reporter never writes the "recovered" line below for it. The same
holds for a run that a later window held again at or after the sample: an
older window's hold of it marks nothing, and the run pages once the window
closes if it is still failed. Nor does such a sample end an incident that was
already paged: if the run, or the later run its incident records, was held
at or after the sample, the incident stays open, the run is not marked handled
and its reminders keep coming until a healthy sample newer than that hold. A
repeated page is accepted; a missed one is not.

A window's close sends no message of its own. At the first firing after it,
the reporter marks a recovered failure as handled and writes one
line in its output, "held during maintenance and recovered:
ti-adapter-boost.service (<window end>)" (the same for "IB Gateway"). A Gateway
that logged in again inside the window is handled at the close, like a unit,
never before; an outage a window held that is still under 10 minutes old at the
close keeps its hold until it pages or logs in. You read these lines in the
reporter's journal on the server: `journalctl -u ti-reporter@boost.service
--since yesterday | grep 'held during maintenance'`. The line is
informational and best effort: if the hold could not be recorded, or the output
cannot be written, the line is lost, and the page for anything still failed is
never affected. A fault in the hold
bookkeeping is reported with the firing's errors and never delays or stops a
page (the Gateway's bookkeeping waits at most 10 seconds for the shared record).
A held failure of a unit that this reporter instance does not itself watch is
left as it is for the instance that does.

## Where alerts go

Alerts go to real channels. You choose them with `-channel`, comma-separated.
The paging invariant above decides when an incident reaches Pushover; ntfy
and the alerts issue receive operational incidents immediately, including scheduled IBKR interruption notices.

| Channel | What it is | Secret |
| --- | --- | --- |
| `ntfy` | Push to your phone through ntfy. With `TI_NTFY_SERVER` set to **your own ntfy server** (on the Lightsail box, reachable only over Tailscale; [server](server.md), "Your own ntfy server") it carries every alert **and the daily summary**. With it empty, or naming the public ntfy.sh relay, it carries incident alerts only | `TI_NTFY_TOPIC`, an unguessable topic name; `TI_NTFY_SERVER`, your own server's URL |
| `pushover` | The second channel, chosen by the owner: Pushover, through its messages API. A page (an urgent alert that needs action) is an **emergency** (priority 2): the Pushover app repeats it every 60 seconds until you acknowledge it in the app or 30 minutes pass; any other alert is **high priority** (priority 1). Every message is a short page: the title, what to do now, where the full text is and the alert key ("Pushover details", below). **Incidents only**: the daily summary never goes here | `TI_PUSHOVER_APP_TOKEN`, the application's API token; `TI_PUSHOVER_USER_KEY`, your user key; optionally `TI_PUSHOVER_URL` |
| `github-issues` | One GitHub Issue per alert, readable on your phone in the GitHub app. **Incidents only**: the daily summary never goes here ("Alerts as GitHub Issues", below) | `TI_GITHUB_ISSUES_TOKEN`, an issues-only fine-grained token; `TI_GITHUB_ISSUES_REPO`, the repository as `owner/name`; optionally `TI_GITHUB_API_URL` (https, or http for a listed loopback host such as `127.0.0.1`; any host other than `api.github.com` must also be named in `TI_GITHUB_API_ALLOW_HOST`, with its port when the URL has one, so the token is never sent anywhere you did not name; the reporter never follows a redirect, so the token goes nowhere else) |
| `stdout` | Prints to the terminal or the system log | none |

PagerDuty is no longer a channel: Pushover replaced it. A command that still
names `pagerduty` in `-channel` is treated as naming any unknown channel: that
name is set aside, the run ends with an error listing the channels there are,
and the other channels still deliver. Take the name out of `-channel`. A state
file that still holds its records loads as before. An incident still open in
PagerDuty from then is yours to resolve there.

Each secret is read from the environment, or, when `-secrets-file` names a
file of `KEY=VALUE` lines, from that file for any name the environment leaves
empty. On the server the secrets go in `secrets.env` (stored encrypted under
`/etc/trend-investing`; edit it with `sudo ti-secrets edit secrets.env`; the
names are in `deploy/etc/secrets.env.example`), whose unlocked copy systemd
hands the reporter as a private credential file (`%d/secrets`). This also
supplies `TI_HEARTBEAT_URL`, which is never printed. Boost needs no drop-in.
Provisioning writes heartbeat opt-out drop-ins for every non-Boost reporter
instance (trad-ira and roth-ira),
`Environment=TI_HEARTBEAT=off`, because a second pinger would mask the
loss of the first. With this switch the reporter pings nothing, even with
a URL in the credential, and prints `reporter: heartbeat: not this instance`
once per firing as information, never an alert.
A secrets file that cannot be read, or a line in it
that is not `KEY=VALUE`, is reported in the run's error, naming the line's
number, never its text; every line that reads is still used.

Each channel is checked on its own. A channel whose secret is empty or
malformed (an empty topic or token, a server or endpoint that is not a
URL), or whose name is unknown, is set aside: the other channels still get
every alert, an urgent alert "the reporter cannot deliver to" that channel
goes to them, the daily summary ends with "Channels not delivering:" and the
channel's name and why, and the run ends with an error naming it. An unknown
name that is not valid text (UTF-8) is shown quoted, with its odd bytes
written as escapes, so the reporter's saved state still reads back. Only when
no channel that reaches you is left does the run stop before sending
anything.

A channel named twice (`-channel pushover,pushover`) is used once. It is a
mistake in the unit, not a channel that cannot deliver: an urgent alert "the
reporter's -channel names pushover more than once" asks you to remove the
extra entry, and the run ends with an error naming it until you do. So, like
any reporter run that fails, it also pages `<host>: ti-reporter@<account>.service
failed` and then its still-failing reminders, and while it stays failed a
second reporter failure joins that episode instead of paging on its own: take
the extra entry out promptly. No channel is set aside, nothing is kept waiting
for it, and the daily summary does not list it.

`stdout` is only an echo for whoever is watching the terminal. It reaches no
one else, so it never counts as a delivery: `-channel stdout` alone is refused,
and a run that has only echoed an alert will send it again next time.

The delivery rules:

- An alert counts as delivered only when every real channel you named has
  taken it. One channel working does not make up for another failing.
- A channel that failed is retried on the next run, and only that channel.
  A channel that already took the alert is not sent it again.
- Each phone send gets its full `-send-timeout` (default 30 seconds). The reporter
  stops asking ntfy or Pushover for the rest of the run after **one request
  with no answer** (a timeout or transport failure) or **two slow or
  unsuccessful answers** on that channel, in any combination. An answer is
  slow if it takes more than half the timeout (over 15 seconds by default).
  A failure, such as a proxy's 502 or an invalid Pushover acknowledgement,
  counts even if it comes back immediately. A slow failure counts once.
  Fast successes neither count nor reset the count. The reporter saves a
  successful delivery even on the second counted answer. A failed send
  leaves that alert due. Pushover sends and cancellations share one count.
  A cancellation succeeds if Pushover says the receipt is already gone.

  Later sends, including unit pages and reminders, and Pushover cancels
  fail immediately on that channel. The log says "not tried: ntfy failed
  earlier in this firing (...)" or "not tried: ntfy answered slowly or
  unsuccessfully twice earlier in this firing" (or "pushover"). The other
  channels keep working. At the next run the count starts over and each channel is
  retried for the alerts still due that it has yet to take. While a channel
  stays slow, that can take several runs. An alert whose cause has ended in
  the meantime may no longer be due.

  **Known limits.** The reporter sets a phone channel aside for one firing
  and tries alerts in the same order each firing. If the same first
  alerts keep failing, later alerts on that channel, such as a Halted alert
  or a failed-unit page, can wait indefinitely. With both phone channels
  set aside, an overdue-order warning that clears before the next firing
  may never reach your phone. The dashboard lists the order only while it
  is still waiting, so it is gone after it clears. A lasting record exists
  only if the GitHub channel is set up, has not stopped for that run, and
  created its issue.

  GitHub stops for the run on a failed listing, a deadline, a rate limit,
  a server error or a request that gets no answer. A 4xx answer to one
  delivery other than a rate limit fails only that delivery. All GitHub
  requests together get one `-send-timeout` per run ("Alerts as GitHub
  Issues", below).

  At the default timeout, a stalled request costs at most 30 seconds, and
  two slow or unsuccessful answers cost at most about 60 seconds per phone
  channel. With GitHub's 30 seconds, the requests that stop a channel
  use at most about
  60 + 60 + 30 = 150 seconds of the reporter's 4-minute `TimeoutStartSec`
  ("When the reporter runs"). The whole run can take longer. Successful
  answers that take half the timeout or less have no combined limit, and
  the unit, clock and Gateway checks have their own limits. A run
  that goes past 4 minutes is stopped by systemd. Every delivery is saved as
  it is taken, so the next run carries on, and the outside heartbeat pages
  if no run finishes for 20 minutes.
- For reconciliation figures and the reasons a comparison failed, read the
  full alert on your own ntfy server or the dashboard. The public ntfy.sh
  relay gets a short form without figures. It names the instruments and cash
  in doubt or, if the reconciliation could not be verified, directs you to
  the private channel for the reasons. GitHub gets that public form with
  further redactions ("Alerts as GitHub Issues", below). Pushover carries
  only the short page ("Pushover details", below).
- **A page always means an incident.** Pushover pages you for every
  alert it is sent, so it is sent incidents only. The daily summary is routine
  and carries your balances, so it goes to your own ntfy server and nowhere
  else: never to Pushover, and never to the public ntfy.sh relay (however its
  address is spelled: a trailing dot, or any non-ASCII address, counts as the
  public relay), which
  anyone who learns the topic can read. A summary never opens an incident and
  is never resolved.
- With no ntfy server of your own taking the summary (ntfy absent, only the
  public ntfy.sh relay, or your server's channel set aside for a bad secret),
  the summary is not sent. The reporter tells you once, as a routine message
  on the incident channels, "<account>: the daily summary has no channel:
  name your own ntfy server" (on Pushover it is a high-priority message, not an emergency),
  and in the unit's output (`journalctl -u ti-reporter@boost`). It is said
  only in a run whose journal reads, since it names the account. Incident
  alerts are unaffected. When the route is simply absent (ntfy not named, or
  only the public relay), the run is not an error; when your server's channel
  is set aside for a bad secret, the run still ends with an error naming that
  channel, as for any channel set aside. Once your server takes the summary,
  the notice is forgotten on the phone channels at once. Its GitHub issue
  closes only after the account save and folder flush that follow every
  delivery; until it has closed, GitHub's record is kept, even while that
  channel is set aside or left out, and the close is retried at a later
  firing ("How an issue closes"). It tells you again only if your server is
  later left out or set aside.
- ntfy takes a message of at most 4096 bytes. A longer one (an alert naming
  many instruments, or a long summary) is sent as numbered parts, each titled
  with the alert's title and "(1/3)", "(2/3)" and so on; read them in order.
  Each part counts as one answer. If a successful part triggers the stop,
  the reporter finishes that message before skipping later alerts. The time limit
  (`-send-timeout`) covers all the parts of one message together, not each
  part, so a message that cannot be sent within it fails the ntfy channel
  only and the other channels are sent the alert without waiting. If one part
  fails, or the time runs out, the whole message is sent again at the next
  firing, so you may see the earlier parts twice.
- The summary's channel failing (your server unreachable, say) fails the run
  with the channel named, and retries the summary at the next firing. It never
  holds back an incident page: the incidents are sent first, to every channel
  that works.
- The summary for a day is sent only once the log records that day's session
  closed. The day's decision and orders are written with the close, so a
  summary sent earlier would be incomplete, and, being sent once per day,
  would never be replaced. Before the close the summary is simply not due.
- If the summary cannot be built (a decision record the program cannot read),
  the incident alerts still go out and are remembered, and the run ends with
  an error naming the record.
- A **new or lost state file replays no history, but pages what is in
  force.** The first time the reporter sees a channel with no record in the
  state file (the file is new, was lost, or you have just named the channel
  in `-channel`), it records that moment for that channel in the file
  ("baselines"), and writes the file before it sends anything, so a run
  stopped midway cannot lose it. That channel is sent none of the routine
  history the log holds from events before it (old refusals, fills, withheld
  decisions). Events at or after it are sent. What is still in force is not
  history: the channel is sent, once, an urgent page "<account>: state at
  reporter start: Halted" (or Degraded, or Normal) naming the engine state and
  its scope, Boost's buys if two orders the venue rejected in a row have
  stopped them (with the count and the orders, and whether the boost is on;
  counted by the engine's own rule, from the latest decision's recorded
  count and the venue's reports and fills since it, so named from the
  report of the second rejection, before the next decision records it; an
  invalid report is a rejection; a fill the engine's fill rule accepts, or
  any report but "submitted", is the venue accepting the order ("submitted"
  is not enough: IBKR's PreSubmitted maps to it and can still be followed
  by a rejection); a fill the rule refuses, a report that does not describe
  the order as released, and a report on an order cleared as never sent
  count for nothing, as the engine refuses them; on a Boost account, a
  clearance the engine's Boost rule refuses (it names an order this run
  never released, one the venue has already named, or another account's) is paged on every
  channel as an urgent "operator clearance <id> refused" alert naming its
  orders, and named on the page; a clearance record the reporter cannot read
  or validate (a record that names an order twice does not validate), which
  the engine also refuses, is paged the same way as "operator clearance <id>
  not read", and its record ID is also shown on the page with "cannot be
  read"; a Boost
  account is the one whose configuration names Boost, so a clearance
  journalled after a fresh run's approval and before its first decision is
  judged the same way; a momentum account's clearances are never read
  this way, since that engine applies them through its own order reports; a decision record the reporter cannot
  read is named "cannot be read: treat the buy stop as possibly in force"
  beside any stop already known, and on a momentum account, which has no
  Boost stop, only as a record that cannot be read), the kill
  switch if it is engaged, every pending cash read, the margin-cushion alarm
  if it is not clear, every open alert, and, while a session is near, any
  failed trading unit. The page names each pending cash read in log order.
  Each stays in the account's standing until a later result for that same
  reconciliation input decides it. A result for another input leaves it
  pending. If the log records a reconciliation result as an input, the
  reporter refuses the journal: in place of the journal's alerts, the
  standing and the summary, it sends one urgent journal-refused page naming
  the record by ID, and the firing fails. The read-only dashboard refuses
  such a log too: its page and `/api/summary.json` show no figure or alert
  from it, only "journal unavailable" (on that account's own card for an
  `-engine-dir`, or for the whole page for a `-journal` file).
  An earlier run's log that records one adds no equity or costs either: the
  equity card names it as the broken link of the chain of runs ("The history
  across restarts"), on every request, including those that reuse the kept
  copy of that log.
  `/api/journal-slice` also refuses the log, showing only
  "journal unavailable" for it. Otherwise each open alert
  (a Degraded, Halted or reconciliation alert you have not acknowledged)
  is then sent to it, its title beginning "state at reporter
  start:", and repeats every `-repeat-interval` until you acknowledge it, as
  on any channel. A pending cash read that is for information is sent to it
  the same way, once, with no repeat. This is per channel: adding Pushover to an account that has
  run for weeks starts Pushover at that moment with the state in force, and
  ntfy, which already has its record, is not sent anything again. A channel
  set aside for a bad secret is recorded too, so what it missed while set
  aside, and the state in force, reach it once it works. A channel that
  already has alerts recorded in a state file written by an earlier reporter
  is not new. If the reporter cannot save a new baseline and no clock
  correction is pending, it drops the new baseline and sends that channel
  every alert the log holds, acknowledged Halted and Degraded incidents
  included, once each as it would
  have been at the time (an emergency on Pushover); and since nothing could be
  recorded, the same happens again at every firing until the file can be
  written (ntfy and Pushover show each again). This is noisy but never silent, and
  each such run ends with an error naming the write (the "reporter: write
  state" row below). The daily summary is keyed by
  its day, not an event, so a new state file sends the latest closed day's
  summary once.
- **If a saved start time is ahead of the clock, the reporter checks the
  whole current log for missed alerts on that channel.** It compares every
  stored start time with each of the firing's two clock readings
  and replaces strictly later times with zero, even for channels set aside
  or omitted. Old alerts the channel never took can arrive, each once:
  refusals, and acknowledged Halted and Degraded incidents too (an
  emergency on Pushover). Recorded keys still prevent resends. You can see
  a duplicate if a restored file lacks the key or the reporter stopped
  between delivery and recording it.

  If the last send time is ahead of the clock, the reporter moves it back
  to the earlier of the two readings and counts the repeat interval from
  there. Until the reporter saves that change, the reminder is due at once
  under the usual paging rules.

  A channel with a zero start time and no state-at-start key gets the
  standing page if anything is in force, even on a later firing. A failed
  page is retried. If nothing is in force the reporter records the key
  without sending a page.

  Before any delivery the reporter saves corrections, removes expired
  receipts and adds new start times in one write. If that fails, or any
  other write of the state file before or between the account's alerts
  fails (even between two channels of one alert, or the paging delay's
  clock saved before an alert is sent), every alert still goes: the
  account's alerts and the state-at-start page sent after the failure, on
  every channel, have titles starting
  "Reporter state not saved.", and the firing fails without pinging the
  heartbeat ([server](server.md), "After a clock step"). A firing that stops early
  (every channel unavailable, or `run.env` unreadable) still saves the
  correction and sends nothing, and a zero already on disk has its folder
  flushed again before delivery; if that flush fails, every alert still
  goes, and the account's alerts and the state-at-start page have titles
  starting "Reporter state not saved." (the Flex-expiry, unit, clock,
  Gateway and daily-summary pages are not marked for this cause). A stop before
  saving can still leave a missed alert hidden once the clock catches up,
  and a failed folder flush followed by a power cut can still undo a zero.
  See [the server manual](server.md), "After a clock step".
- The reporter remembers what each channel has taken in its own state file
  (`-state`, `<instance>.reporter.json`). It flushes the file to disk before
  the run ends so a power cut cannot leave it empty. Even before the first
  delivery the file has a list of keys, which can be empty (`{"keys":[]}`).
  Older files can omit send times (`sent`), repeat counts (`repeats`) and
  channel start times (`baselines`).
- **An unreadable state file stops the run.** The reporter refuses incomplete
  JSON, a missing `keys` list, any `null` value, a field of the wrong type,
  or an unknown or repeated field. Each key in `keys`, `sent` and `repeats`
  must have a channel or bookkeeping name before the first `|` and a
  nonempty identifier after it. Each channel send time needs a matching
  delivery in `keys`. In this file, a channel's repeat count also needs that
  exact key, except for GitHub close records and failed-unit bookkeeping.
  The shared unit-failure record, the host clock and Gateway records don't
  check this yet; they refuse only
  a count out of range.
  Bookkeeping times such as observations and escalation deadlines can
  stand alone. A Pushover emergency receipt (`receipt:...`) or its pending
  cancellation (`cancel:...`) is kept in `keys` only, never with a send
  time or a repeat count. Repeat counts must be zero or positive and leave room for one
  more repeat. The reporter never writes a count it would refuse: a count one
  below the largest number it can hold stays there at its next repeat.
  In the account's state file, the reporter refuses a count if its
  required key is missing, the count is negative or it equals the largest
  number the reporter can hold. It keeps the count unchanged and continues
  delivery without using it. A count too large to read at all makes the file
  unreadable. On ntfy and Pushover the alert's next repeat is counted as
  if it had taken none. When it is the count's key that is missing, a
  delivery on ntfy or Pushover is sent as a first page and recorded as any
  other; the count is kept beside it as it was, and later firings read it as
  an ordinary count, which neither channel sends a number for. The reporter
  never drops a refused count itself, even when the alert's incident ends. A refused count under the GitHub issues channel's
  records (a repeat's comment, a close retry, an issue left open, the cursor where
  its closed checks resume) sets that channel
  aside for the firing: nothing is written to GitHub or recorded as
  delivered there, the other channels page that the reporter
  cannot deliver to github-issues (the page says the secrets are not at
  fault; once for as long as the count stays refused, except that a
  firing that cannot read the journal's account keys the page by the
  reporter's `-account` name, or without one the journal's file name, so
  it can be paged a second time under that name; the next firing that
  loads no such refused count ends the incident under every name its page
  can have carried, so a later one pages again), and the run's error names
  the channel set aside every firing. Every alert is still sent on the other
  channels and recorded, and every firing fails with "repeat counts in the
  state file are refused, kept and not used", naming the file but never the
  record's key. In the shared
  `unit-failures.json` such a count is an unreadable file, as below. The file reader accepts future channel start times. The
  account reporter corrects them as described above. A future escalation
  deadline is valid.

  The reporter leaves the refused file untouched and exits with an error
  that names the file. JSON decoding errors give a byte offset and omit
  the file's contents. The reporter checks the account's file before
  setting a new baseline or sending anything. It checks the shared
  `unit-failures.json` (below) against the same delivery rules after
  delivering the log's alerts. A refusal there still pages each failed
  trading unit unrecorded first, on every channel, and the firing goes on to
  the clock and Gateway checks and fails at the end. The Gateway check still
  pages an outage; only its bookkeeping of a maintenance hold in the shared
  record fails, and its own error is reported. The two files fail
  differently: an unreadable account file stops the whole firing before
  anything is sent, an unreadable `unit-failures.json` does not (see the
  two troubleshooting rows "the state file is unreadable"). Starting over could hide earlier alerts that only go out
  once.
- Beside the state file the reporter keeps the shared records
  (`host-clock.json` for the clock, `unit-failures.json` for failed units),
  `host-gateway.json` or `host-gateway-<instance>.json` for the Gateway, and
  the marker `<account>.ran`, which says the account has run. An empty
  `.lock` file sits beside each of these records except the marker.
  If the clock's consecutive failure count or a repeat count in a clock or
  Gateway record is negative or at the largest number the reporter can hold,
  the reporter refuses that count but still runs the check and sends the
  clock-drift or Gateway page when due, since a page is never withheld. A
  refused repeat count is set aside, as in the account's own state: the
  page may repeat. A refused repeat count under the GitHub issues channel
  sets that channel aside for the check, as in the account's own state: it
  is sent nothing, its records are kept, and the other channels still page,
  so a reminder is never recorded as posted when it was not. A refused
  failure count makes one failed check page at once, and the page says how
  many checks in a row have failed is not known rather than give a number.
  Every save keeps the refused count as it was read, and the firing then
  fails with the unreadable-state error (see "The reporter itself"). Since
  every reporter on the host shares `host-clock.json`, a refused count there
  fails every reporter's firing, and withholds every heartbeat ping, until
  it is corrected. A count member that is null or named twice (the failure
  count, a repeat count, or the Gateway's `quiet`, `restarts` or `baseline`)
  makes the record unreadable. A field is named twice even if the second
  spelling differs in case (`Quiet` after `quiet`) or matches under Unicode
  case folding (`reſtarts` after `restarts`). Inside `repeats`, keys still
  have to match exactly to count as duplicates.
  The Gateway's `quiet` count is never advanced
  past the largest count accepted, and one that is negative, at the largest
  number, or at two or more while a failing start is open counts from zero,
  so a failing start still needs two quiet firings in a row to close.
- Secrets (the ntfy topic, the Pushover token and user key, the GitHub token) never appear in output or errors.

Pushover details: you buy the Pushover app once, create an application named
"Trend server" (its API token is `TI_PUSHOVER_APP_TOKEN`) and copy your user
key from the dashboard (`TI_PUSHOVER_USER_KEY`); [server](server.md), "The
pager", has the steps. The reporter posts a form to
`https://api.pushover.net/1/messages.json` (`TI_PUSHOVER_URL` names another
endpoint, which must be https, or http on this machine's own loopback address
for a stand-in; the reporter never follows a redirect, which could carry the
token elsewhere, and treats a 3xx answer as a failure) with the token, the user key, the
alert's title (at most 250 characters), a message and a priority. The message
is a **short page**, not the alert's full text. Pushover cuts a message at 1024 characters, and a long page, such as a
Degraded reconciliation's, lost the sentences that say what to do. The short
page has four parts, each separated by a blank line:

1. the alert's title: the account and its state;
2. what to do now: the first sentence of the "What you do" cell of that
   alert's row in this manual, as a phone shows it (a link's text without its
   address, no backticks). Where that cell gives one clause per level or
   reason (the margin cushion's warning, urgent and clear; a withheld sale's
   reason), the page carries the cell's first sentence when it opens with one
   (for a sale to make by hand: read the full alert first, then, before any
   hand sale, stop the adapter, then the engine; on a blocked history:
   approval is blocked, with the orderRef check) and the clause of the
   alert's own level or reason; an unknown one points to this chapter's index
   of alerts. A page whose full alert can say approval from this history is
   blocked opens "Read the full alert first" (the urgent margin cushion
   "Urgent: read the full alert first"), and names no stop, order, resume or
   fresh run before you read it; the two titles a blocked history gives a
   refused or withheld sale ("check IBKR by orderRef first") open "Approval
   from this history is blocked" instead, with the stop only where the
   program will not make the sale. A page whose full alert cannot say
   approval from this history is blocked, but whose line names an order, a
   cancel, a fresh run, a resume, an engine or adapter start, a hand sale, or
   a runbook or manual row that leads to one, opens "Read this alert and every other
   alert first" instead, and gives its own steps only after "otherwise".
   Read every alert on the dashboard: its list for each account is rebuilt
   from that account's log by the reporter's rules, acknowledged alerts
   included, and every alert that can say approval is blocked is one it lists
   (it does not list the server's own alerts, and none of those can say it).
   Your private ntfy server keeps messages for 12 hours only, and Pushover
   carries only these short pages. If you cannot open the dashboard, or its
   list says the order records cannot be read, treat the history as blocked.
   An alert counts when it says approval is blocked of its own account's
   history, not when it names it as a condition, as this opening does. It
   counts for every account until its own account has started a first run
   from IBKR's book ([restart](restart.md), "A listing that could name the
   sale"), which carries nothing over. A broker listing that blocks the
   history raises its own page, `<account>: approval from this history is
   blocked, check IBKR by orderRef first`, from that listing's record; a
   refusal of the operator tool's for another reason (an order in a
   `-never-sent` file, a damaged refusal mark) is not announced by any page. The lines that name such an act only to
   forbid it, or that open with their own IBKR check (an order retired or not
   acknowledged, a clearance refused or not read, a sale back to 98% released
   for sending or partly filled), keep their wording. An alert title the manual does not know gets: find its row in "Which
   chapter explains each alert", and until then read the full alert on the
   reporter's other channels, place no order, start no fresh run and never
   resume a stopped run. The IBKR-unreachable page opens with the
   refusal to restart the Gateway or start the adapters by hand. It then
   tells you to read that Gateway's healer journal for diagnosis, wait for
   the healer inside a scheduled window and otherwise stop and tell the
   developer. The explanation of stand-down rows stays in the manual.
   A Gateway named with its instance, `IB Gateway
   (trad-ira)`, gets the joint Gateway's sentence with that instance's unit
   (`ti-gateway@trad-ira`), login-failures file and healer journal
   (`ti-gateway-heal@ti-adapter@trad-ira.service.service`). An open alert sent again
   at the reporter's start, its title beginning `state at reporter start:`,
   gets its own alert's sentence. A failed-unit page sent without the
   unit-failure record (its lock could not be got, or the record could not
   be read; "Maintenance windows", above) ends this part with a short
   "Not recorded" warning to acknowledge it by hand, since Pushover carries
   no body and this part is never cut. For the same reason a clock page ends
   this part with the notes its body opens with, in the same order: first,
   while an earlier clock issue's GitHub close is pending, that the earlier
   issue may still be open and its state is unknown ("How an issue closes",
   below), and then that the run of failures could not be saved, so the
   reporter is paging immediately;
3. where the full text is: `Full text: the reporter's other channels and the
   dashboard` for most alerts the dashboard lists, and `Full text: the
   reporter's other channels` for one the reporter raises from the host (a
   failed unit, the Gateway, the clock, the state at start), for a notice
   about an order (not acknowledged, acknowledged or retired) or about a
   venue report or an operator clearance not read or refused, and for a
   sell-ended page delivered only after the account's next decided rebalance
   took its card off the dashboard. The dashboard does list an order not
   acknowledged and a report or clearance not read or refused ("Reading the
   page", below); their pages just do not mention it;
4. `Alert: <key> (<account>)`, the key you acknowledge it with when it names
   no account number; one that does reads `[redacted]`, and you read it on
   the server ("Account numbers on the phone", below).

After you install the reporter update, a reconciliation that finds an
unexplained difference looks like this on Pushover.

```text
[redacted]: reconciliation unexplained (morning:r)

Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise follow docs/runbooks/reconciliation.md, "First, in every case".

Full text: the reporter's other channels and the dashboard

Alert: [redacted] ([redacted])
```

Read the full key on the server before acknowledging this alert. For the
full text, use your own ntfy server (account numbers masked) or the dashboard
for alerts it lists. The public ntfy.sh relay gets the public version when
there is one. The private GitHub alerts repository uses that same version
when available and redacts it further. A channel the reporter cannot reach
carries nothing until it recovers.

The instruction and the full-text line are never cut. To fit a long message,
the reporter first shortens the title with an ellipsis down to 120 characters
and then shortens the key and account. Each also has its own limit (the
key at 512 characters, the account at 128; a longer one is cut with an
ellipsis). On the page "the history of earlier runs is unavailable" for an
account named in the configuration with a name of at most 8 characters,
such as the dry-run `trad-ira` (each longer character of the name leaves
three fewer for the log names), the key stays whole while its two log names (the current log and the earlier one)
are at most 31 characters each, 62 together. That bound is for the longest
key, a repeated-key break or one at an earlier log that records a
reconciliation result as an input, whose keys are as long; the other causes
have more room. Today's
`run-YYYY-MM-DD.log` is 18, and nothing checks the limit. On paper or live
the account is an IBKR number, so the phone shows the whole key as
`[redacted]` and this limit does not apply. A longer name cuts
only the key, never the title or what to do; read the key on the server
before acknowledging. A title the program does not know gets, as what to do, a pointer
to "Which chapter explains each alert". A pending cash read that is for
information says "Nothing now, if you moved money that day; otherwise check
IBKR's activity for the transfer" in place of its title's sentence, which
points to the recovery runbook. When the Flex reader's final line matches
its [error 1012](reconciliation.md#flex-token-expiry) message exactly, the
page gives the fixed token renewal instruction. A diagnostic quoting that
message gets the general failed-unit advice. The page "the reporter cannot
deliver to github-issues" sent because its records in the state file are
refused says "The secrets are not at fault: keep the state file as it is,
without moving or editing it, and have its refused repeat count corrected;
journalctl -u ti-reporter@<instance> gives the cause, which the alert's key
may not." in place of its title's sentence. Its key always keeps the
legacy wording ("repeat count out of range"), whichever cause refused the
count, so the incident has one identity across both causes and is paged once.
The test of the manual
(`internal/manualaudit`) holds every alert's sentence to its row, so editing
the first sentence of a row's "What you do" cell changes the page with it.
One alert is always one
message, so a long alert never opens a second emergency. A page carries priority 2 with `retry` 60
(seconds between the phone's repeats; Pushover's minimum is 30) and `expire`
1800 (when it stops; Pushover's maximum is 10800); anything else is priority 1.
The reporter masks account numbers as described in "Account numbers on the
phone" below and sends no secrets in the page. It reads Pushover's answer back, in full
and within a size limit: only a 2xx answer whose whole body is one JSON object
with `"status":1` is a delivery. Any other answer, a cut-off or oversized one,
or none, is a failure that is retried at the next firing, and the error is a
fixed message with the HTTP status code, or the kind of network fault (timeout,
DNS, refused connection, TLS), never the token, the user key or the address.

Pushover has no de-duplication key. Once the reporter records a delivery,
it sends the alert again only under the repeat rule above. A message
Pushover rejects opens nothing. If Pushover accepts the message but the
connection drops or the run stops before the reporter saves the answer,
it may be sent once more, at the next firing that still finds the alert
due and eligible for Pushover. If the unit has recovered by then, or the
page no longer goes to Pushover, the failure page is not sent again.

For a failed unit, both the rule against sending a second emergency and
automatic cancellation apply only to pages delivered through the unit-failure
record and recorded there. A page outside it may repeat, and the reporter
cannot cancel it when the unit recovers:

- A page sent unrecorded. Its instruction ends with "acknowledge it by hand"
  or adds a troubleshooting reference after those words.
- A page whose own save to the record failed. Its copies on the channels it
  reaches after the failure are marked, as are the pages and reminders started
  after that failed save in the same firing (if the failed save was the last
  one, no copy is marked, though the hook or the check still fails with
  `reporter: write state`). Their Pushover title starts "Reporter state not saved." (the instruction carries
  no extra ending) and their full notice ends "acknowledge it by hand." Such a
  later page may itself still be recorded, and is then cancelled as usual.

**Acknowledge each page marked either way in the Pushover app**, and after a
"Reporter state not saved." page also any failed-unit emergency from the same
firing that keeps repeating.

The reporter saves each recorded emergency's receipt in its state file
(never printed or logged). When an incident ends (the clock check passing
again, a Gateway logged in again, a failed unit seen well, a cleared notice,
a tracker count no longer refused that ends the records set-aside page),
the reporter uses the saved receipts to cancel that alert's emergencies
through Pushover's receipt API, so the phone stops repeating a page whose
fault has cleared. A cancel that fails
is kept and tried again at the next firing until the emergency has run its
30 minutes (plus 5), when Pushover has stopped it and the record is dropped.
Every firing drops the receipts that are past that, whatever alert they were
for, so a page that repeats for days does not fill the state file; the age is
read from the server's clock, and a receipt that looks newer than the clock
(the clock went back) is kept. If the clock was wrong when the page was sent
and has since been corrected, a receipt can be dropped early: the page then
runs until you acknowledge it or it expires. With a usable, saved count,
the reporter pages only after two failed clock checks in a row. A clock
corrected between checks can therefore go unremarked.
The reporter keeps the receipt when the incident clears while the
Pushover channel is set aside for a missing secret, and is cancelled when the
secret is back. If the channel is still away when the receipt passes its
expiry and margin, the receipt is dropped anyway, together with the record of
the cleared incident, so nothing is left in the state file. A receipt Pushover no longer knows (HTTP 400 whose answer says
the receipt was not found) has nothing left to cancel; any other 400, such as an
invalid application token, is a failure that is retried. An emergency whose
answer carries no usable receipt is still a delivery (the phone rings), but
the reporter prints a warning that it cannot be cancelled and it runs until you
acknowledge it or it expires. An answer with anything after its one JSON object
(a stray bracket, a second object) is not a delivery, and only a space, tab, newline or carriage return may follow the object. The journal's acknowledgement does not
cancel a page: it stops the
reporter's repeats, and the page already sent expires on its own or when you
acknowledge it in the app.

### Account numbers on the phone

**This reporter update is built but not yet installed on the server.**
Until it is installed, ntfy and Pushover may still show account numbers.

The updated reporter uses `internal/phonemask` to check each copy it sends
to Pushover, your own ntfy server or the public relay. In the title, body,
public body and account field it replaces each IBKR account shape with
`[redacted]`, using the shared rule in `internal/accountid`. It checks every
position in a word, a run of letters A–Z, a–z and digits. Upper-, lower-
and mixed-case shapes count everywhere, including in delivery IDs, escapes
and hexadecimal digests. This applies even if the journal names another
account or the reporter could not read it.

- A live ID starts with `U` and has at least four digits. The reporter masks
  the entire digit run, so `xu0007y` goes as `x[redacted]y`.
- A paper ID starts with `DU` and at least four digits, or with `DU` or `DF`
  and at least five letters or digits including a digit. Letters can come
  before the first digit. The reporter masks the whole run of letters and
  digits from the prefix, so `xdFabc1234y` goes as `x[redacted]`.
- One or two letters followed by five to nine digits also count. Matches
  can overlap. In `xU000007y`, both `U000007` and `xU000007` qualify, so the
  phone shows `[redacted]y`.

The reporter checks for an account after a Go escape in a quoted message
or order ID, so `bad\nDU0000002` goes as `bad\n[redacted]`. It also checks
the literal text, including the escape itself. A delivery ID of `bad\u1234`
goes as `bad\[redacted]`, and `bad\\u0007` goes as `bad\\[redacted]`.
Even a genuine `\u2028` goes as `\[redacted]`. An account can start inside
an escape, so `\x1DU0000003` goes as `\x1[redacted]`.

The same check applies to commits, SHA-256 digests
and [service values](operator.md#checking-the-switch). For example,
`ef12345` is masked even inside a digest. If a key contains such a match,
the phone shows `[redacted]` for the whole key.

One value is exempt from the case-insensitive check: the invocation ID at the
end of a failed unit's own key, `unit-failed:<unit>/` followed by exactly 32
lower-case hex digits, where `<unit>` is the `ti-….service` name of a unit
the reporter watches ("A failed unit" in [the server chapter](server.md#a-failed-unit)).
systemd makes that ID up at random for each run, so it holds no account data,
but most of them contain a run such as `f717308` that reads like an account
and would hide the whole key. The exemption applies only to a failed-unit
alert's own key, and only where that key is written whole: an ASCII
letter, digit or backslash just before or just after it makes a longer word
that gets the normal check. So does an escape such as `\n` written into the
text on either side: before the key, its last character is a letter, and
after the key, its first is a backslash. The unit name is
still checked, and so is the ID against the accounts the reporter knows and
against upper-case shapes. An ID of any other length or case, a key-shaped
text in any other alert or another run's key quoted in a journal line gets
the normal check and is redacted when it holds an account shape or a known
account. A key named by the time of the page instead of an ID is checked
like any other text.

The reporter also checks for the account named in the alert and any
account learned from the journal, ignoring case. A configured dry-run
alias such as `0000007` is masked as a whole word, as in `host-[redacted]`,
while `10000007` stays readable. Host and instance names such as `node1`
stay readable unless they match one of these checks.

The initial case-sensitive checks can hide more text. If a malformed
escape such as `\e` has an upper-case account at the end of its run of
letters and digits, the reporter masks the whole run after the backslash.
For example, `\U123456X12345Y12345` goes as `\[redacted]`. Before the
case-insensitive check, the reporter also checks the letters, digits and
backslashes beside an existing redaction. If any part between backslashes
ends in an upper-case account, it masks the whole run, even the text before
or after an escape. For example, `xU1234567U12345` goes as
`[redacted][redacted]`, `xU1234567U12345\nend` as `[redacted][redacted]`,
`U12345DU1234567x` as `[redacted][redacted]` and `bad\nU12345DU1234567`
as `[redacted][redacted]`.

If the reporter finds an account number in a key, it replaces the whole
key with `[redacted]` wherever it appears.
Each place the key appears ends a word, so an account number written right
before or after it is still masked. Where the key and an account number
overlap, the two are replaced by a single `[redacted]`. If two copies of the
key overlap, the same redaction also covers the letters and digits touching
either end, since they may be part of an account number. A copy that only
touches an overlapping pair, without sharing a character, is its own
`[redacted]` and ends that reach: with the key `x:U1234567:x`,
`keepx:U1234567:xx:U1234567:x:U1234567:x` goes as
`keep[redacted][redacted]`. The start and end
of every place the key appears are word edges on their own, whatever the
other places are, and so is every letter or digit inside a copy of the key.
An account number that starts anywhere inside one copy of the key and ends
where the next begins is read whole: with the key
`order:AB12345`, `order:AB123456789order:AB12345` goes as
`[redacted][redacted]`. Letters and digits between two copies of the key stay
readable only when no account number between word edges covers them:
`order:AB12345x1order:AB12345` goes as `[redacted]x1[redacted]`. The account field
Pushover shows has the key replaced too.
This includes a reconciliation key and a lost-heartbeat key when the journal
names the paper account. For a repeating alert with a hidden key, ntfy tells
you where to find the full key on the server. A failed unit's key names the
unit and its failed run, so it stays readable when it contains no account number.

The reporter's own record of what it sent, its repeats and its Pushover
receipts keep the full key, so masking changes nothing about when an alert
repeats or stops. The alert is acknowledged on the server, as before
("Repeated until you acknowledge it", above), with `operator acknowledge`
([operator](operator.md), "Acknowledging an alert") and the full key.

The phone copy cannot tell you that key: every key that carries an account
number reads `[redacted]` there, so two alerts of the same kind, or the same
alert for Boost and for the IRA, look alike. Nothing on the server lists the
alerts still waiting for an acknowledgement with their full keys either. The
alerts repository also redacts account numbers. The reporter's state file,
`/var/lib/trend-investing/reports/<instance>.reporter.json`, is a record of
deliveries, not a list of live alerts: its `ntfy|<key>` and `pushover|<key>`
entries keep keys of alerts already resolved or acknowledged, a key appears
there only for a channel that took it, and a key's first word does not always
appear in the alert's title. The phone copy cannot tell the accounts apart
either: it does not say whether a `[redacted]` page is Boost's or the IRA's.
So acknowledge only a key you have identified from the server's own records,
never one picked by elimination or from the phone copy:

1. Use the latest copy of the alert on the phone only as a prompt to look:
   note its kind and the state it names. Its arrival time is only a rough
   guide: the state file records the reporter run's time, not the moment a
   copy arrived.
2. On the server, read each instance's state on the dashboard or with
   `journal-query`, and the state file with `sudo`, for each instance that
   could have raised it. The state file's `sent` entry for a key on a channel
   is the time of the last reporter run that delivered that key on that
   channel; each repeat overwrites it, so an earlier copy matches no entry,
   every key delivered in one run shares that run's time, and a copy whose
   delivery answer was lost (see "Where alerts go", above) may reach the
   phone with no entry at all.
3. If live keys of that kind exist for more than one account (Boost and the
   IRA both Halted, say), do not acknowledge from the phone copy at all: it
   cannot say which one it was. Work per instance from the dashboard or
   `journal-query`, and acknowledge a key there only once you are dealing
   with that instance's incident.
4. Acknowledge a key only when the server's records show that this key is
   the live incident you mean: the dashboard or `journal-query` names that
   incident (its instrument or month, for a withheld pick or a held-back
   sell, where one account can have several live keys of one kind), and the
   key's account, the part after the last `@`, is the installed account's
   IBKR account number, the one `engine_account` prints for the instance you
   mean ([operator](operator.md), "Acknowledging an alert"); it is never the
   instance name (`boost`, `trad-ira`). The command there checks that match
   before it writes anything. Several live keys for one account can each be
   acknowledged this way, one at a time, each once identified.
5. When you are unsure, do not acknowledge: acknowledging the wrong key stops
   the repeats of a live incident. Let the alert repeat while you check, and
   acknowledge once the key is clear.

## Alerts as GitHub Issues

The server's reporter and failed-unit hook name `github-issues` in
`-channel`, so once the token and repository are filled in, every alert also
becomes an issue in the repository named by `TI_GITHUB_ISSUES_REPO`, with the label `alert`. It is a
third place to read the alert, with the context beside it, in the GitHub app
on your phone. The alerts repository is **private**; only the code and the
fix PRs are public (see "Two repositories", below). Pushover still pages you, and ntfy still pushes; the issue is
not a replacement for either, and a fault in it never holds them back: every
alert of a firing goes to its currently eligible phone channels before any goes to GitHub, and
so does every reminder of a failed unit. A firing's work on GitHub, every
request of every alert together, is bounded by one `-send-timeout`, counted
only while GitHub is being asked (the firing's own work between two alerts,
such as the unit and clock checks, does not use it up), and when GitHub
cannot list the alert issues, runs out of that time, limits the rate, answers with a server error (5xx), or cannot be
reached or stops answering half-way, it is not asked again in that firing:
the firing's other alerts fail on it at once and are all sent again at the
next firing. If GitHub returns something other than a list of issues, the
reporter also stops asking GitHub for the rest of the firing. If a comments
page isn't a list or one of the reporter's own comments lacks its text,
only that delivery fails.
If GitHub answers a lookup of one issue but the answer doesn't name that
issue and say whether it's open or closed, the reporter keeps the issue's
record. A "not found" (404) or "gone" (410) answer still means the issue is
gone.

**What an issue holds.** The reporter redacts the title and body, using
the public body whenever the alert has one. Under "Last journal records
(redacted)" it adds the journal's last ten records, one line each, then
the output of three `journal-query` reports over
the journal (`reconcile`, which is the reconciliation detail, `refusals` and
`orders`), each cut to its last ten rows. A line or a table cell longer than 4,096
bytes is cut there and ends " [cut]". These tables, like the
dashboard's journal-slice tables, show a tab, line break or other control
character in a cell as a backslash escape, as `journal-query`'s text table
does ([journal-query](journal-query.md), "Running it"); in an issue, the
redaction may then mask the digits of an escape such as `\x1b`. A journal over 64 MiB is not read for
the issue: the issue carries no journal part, only the line "evidence
withheld: journal over the limit", and so does every later issue while the
journal stays over it (the journal itself is on the server). A hidden line at the end ties the
issue to the alert's key; leave it alone, and leave the `alert` label on the
issue, since the reporter finds its issues by that label. GitHub takes at
most 65,536 characters in an issue or a comment, so a longer one is cut: the
journal part first, then the alert's text, ending "[cut to fit GitHub's
limit; the rest is in the journal on the server]".

**One issue per alert.** An alert is one issue however many times it is sent.
An alert that repeats until you acknowledge it ("Repeated until you
acknowledge it") adds one comment per repeat to the same open issue, never a
second issue, so your phone buzzes at each repeat as it does for the other
channels. A failed unit's hourly reminder is a comment on its issue too. A
delivery the reporter sends again, because GitHub's answer was lost, writes
nothing more: each comment carries a hidden line naming its repeat or its
reminder, and one already there is not posted twice. Only the reporter's own
comments (those of the token's user) count: a hidden line someone else
pasted into a comment does not stop a repeat. A comment GitHub names no
author of could be the reporter's, so then nothing is written and the
delivery fails (it is tried again at the next firing). An alert that comes
back after it resolved is a new incident and opens a new issue.

**What is kept out.** The alerts repository is private, so only you (and anyone
you add to it) can read an issue, but it can be shared or made public later,
so the redaction holds regardless.
The reporter therefore writes only the alert's *public* text when it has one,
the text that names what is in doubt and carries no balance (the same text
the public ntfy.sh relay gets), and it removes, from every part of the issue,
each secret in the secrets file, every IBKR account id (one or two capitals
and five to nine digits; U or DU and four or more digits; a paper account's
DU, or a paper advisor account's DF, and five or more capitals and digits,
such as DUX1234567 or DF1234567, removed whole; a word of capitals with no
digit, such as DURATION, is kept, since no account number lacks digits: the one pattern the replay
and the adapter mask by too, `internal/accountid`), any GitHub token, any Tailscale host name (`...ts.net`) or
address (`100.64.0.0/10`), this server's own names, and every figure. A
secret or name shorter than six characters is removed where it stands as a
word. The issue carries no quantity, price, limit, fill, share count,
position, size or P&L, in any part of it:

- in the journal records, the value of any field that holds cash, equity,
  liquidation value, margin, an amount, a cost, an account, a quantity, a
  price, a limit, a fill, shares, a position, a size, a weight or a P&L is
  replaced wherever it sits, and so is every other number;
- in the query output, the same rule leaves out those columns;
- in the alert's text and in every other piece of text, each number is
  replaced: a digit of any script, and every other numeral (a superscript, a
  fraction, a circled number, a roman-numeral character), whatever stands
  beside it (a letter, a currency sign, a dash, a colon, `#`), unless the
  whole word it sits in is on this list, and only this list:
  - an ISO date `YYYY-MM-DD`, in a year from 1900 to 2099, on the calendar
    (a real month and a day that month has: `2024-02-29` is kept,
    `2026-02-31` is not), alone or followed by `T` and a time `hh:mm` or
    `hh:mm:ss` on the 24-hour clock (`00:00` to `23:59:59`), with no
    fraction of a second, optionally ending `Z` or an offset `+hh:mm` or
    `-hh:mm`, such as `2024-01-02T21:00:00Z`; a date followed by a `T` with
    no time after it is not kept, and neither is a time of day on its own
    (`21:00`);
  - an ADR's number, four digits after `ADR `, such as `ADR 0019`.

  Everything else goes: a record number, an order or fill name such as
  `tw-17`, a duration such as `30m` or `5s`, a version such as `v2`. The
  issue needs none of them; the hidden line ties it to its alert.

Each is shown as `[redacted]`. A secret is removed also in the escaped form
a journal record writes it in. So an issue tells you what happened and where
to look, and the figures stay on the server: read them with `journal-query`
or on the dashboard. The daily summary carries your balances and is never
sent here.

**How an issue closes.** For account alerts the reporter finishes every
delivery attempt before it closes issues. It first saves the account record
and flushes its folder to disk. A failed folder flush can leave a replacement
file in place, so even a close already pending in that file waits for a
successful flush. No page waits for this final check. The reporter closes
acknowledged alerts and ended information alerts first, then forgotten
alerts (history, restored log and the two incomplete-read alerts), then
Flex alerts and the notice that the daily summary has no channel. Unit,
Gateway and clock checks handle their own closes separately.

If a required save or the flush fails, the firing fails, spends no close
try and leaves all those account issues open, a close already pending from
an earlier firing included. The log identifies the failed step. An issue
the unit, Gateway or clock checks closed earlier in the firing stays
closed.

```text
reporter: the state could not be saved before the issues were closed, so no forgotten issue closed, nor any Flex, summary-notice or acknowledged issue, at this firing; a later firing closes them
reporter: the state folder could not be flushed to disk before the issues were closed, so no forgotten issue closed, nor any Flex, summary-notice or acknowledged issue, at this firing; a later firing closes them
```

With no close due, a failed flush reports only that the state folder could
not be flushed. If the final check stalls, systemd stops the reporter at
four minutes. The failure hook can stall on the same disk. For the reporter
that sends the outside heartbeat, the missing ping is then the fallback.

The reason for closing an issue depends on the alert.

- an alert that repeats until you acknowledge it closes when the journal
  records your acknowledgement (`operator acknowledge`); it is not opened
  again;
- a pending cash read that is for information closes when the difference is
  decided, or when you acknowledge it, if that is sooner; after a fresh run
  that replaced it, close it by hand ("Action needed or for information");
- for Flex and the summary notice, the reporter cancels any outstanding
  emergency and forgets phone deliveries when the alert ends. It keeps
  GitHub's delivery until the issue closes, even while that channel is set
  aside or left out of `-channel`. A deferred close waits for a firing that
  can reach GitHub and sees the recovery again. The token check
  needs a valid date for that login or an urgent stage replacing its weekly
  warning. The reading check needs a configured ledger and no missing
  reading. The notice needs `-summary`, a readable journal and a channel
  that takes summaries, even if no summary is due.

  When the reporter sends the urgent Flex token alert for the same expiry
  date, it closes the weekly issue with “Closed: this warning reached the
  urgent stage. The Flex token still needs renewal: follow
  docs/manual/reconciliation.md, "Flex token expiry", to renew it and
  record the new date.” The comment names the renewal steps itself, so it
  holds even if no channel delivered the urgent alert. This applies even
  if the reporter used the saved date because the setting was missing or
  invalid, or GitHub refused to open the urgent issue. If you renew the
  token and record a new expiry date before that closing comment is
  posted, the old alert's issue closes with “Resolved: this alert has
  cleared.” A closing comment already posted is kept when a failed close
  is retried, so an issue whose escalation comment went through keeps it.

  If the issue closes but the last save is lost, the next such firing
  drops the delivery without a second closing comment. If the fault comes
  back while GitHub's delivery is still kept for its close, the phone
  channels get a fresh alert under the usual delivery rules, but GitHub is
  not told of the new incident: every such firing fails with a GitHub
  delivery failure, `github-issues: <alert key> fired again while the
  close of its earlier GitHub issue is held until a firing's state is
  saved; this incident is not on GitHub until that close is saved`, and
  the summary notice is also shown in the unit's output. The reporter
  marks the kept delivery as held in its state file when the alert ends,
  so a clock step never changes which delivery is held. A delivery
  saved by a reporter version without the mark is the open incident's
  own, not a held one, except a Flex alert's GitHub delivery saved with
  no record that the alert is open: that version kept it for the close
  of an ended incident, so it is held too, and the recurrence fails on
  GitHub while every other channel is still sent it. The kept delivery is left as it is, also while GitHub is left out or set aside, so once
  the alert ends again a firing that reaches GitHub closes the old issue
  as above; the incident after that opens its own issue. Read the phone
  alert and the journal for the incident meanwhile;
- a page the reporter resolves for the other channels, such as a failed unit
  that recovers, a Gateway that logs in again or a clock check that passes
  again, closes its issue in the same firing. If the `github-issues` channel
  is set aside then (its token is missing, say), the reporter keeps its record
  of the issue in its state file, across restarts, and closes the issue in the
  first firing in which the channel works. If the same fault is back by then,
  the old issue stays open until that fault is over too. A Gateway's issue
  gets a comment about the new outage; a clock check's gets none, so its text
  and time are the first fault's, and the new one is told only by the page. A
  failed unit is different: each failure has its own issue, so the new failure
  is paged and opens another, and then the earlier one is closed. Only when
  the very same failed run is reported again does its old issue stand for it:
  the issue then gets a reminder in the first firing in which the channel
  works, and every reminder says "still failing since" the new report, not the
  first one. Before it closes the issue of a Gateway that logs in again or a
  clock check that passes again, the reporter saves to disk that your phone
  channels have forgotten the page, together with the passing check or the
  login. If that save fails it closes nothing, the firing fails, and a later
  firing closes the issue. Until then a sounding Pushover emergency is not
  cancelled either. Acknowledge it by hand in the Pushover app.
  After a saved recovery, a new fault pages your phone afresh. For the
  clock, even a power cut that leaves old delivery records beside a
  passing check cannot suppress the next page. If GitHub is working
  when the clock fails again, the reporter tries it again when the page
  is due. If the reporter closed the earlier issue, it opens a new one.
  An issue still open covers both faults. The earlier issue is kept only if
  that send succeeds, so the page that comes due while the earlier close is
  pending warns that an earlier GitHub issue may still be open and its state
  is unknown: check it on GitHub but do not close it. The warning reaches
  ntfy, where the page's text begins with it; Pushover, which carries no
  body, where it comes at the end of what to do; and GitHub only when the
  page opens a new issue there. An earlier issue still open on GitHub is
  left exactly as it was: the reporter adds no comment to it and does not
  change its text, so it still shows only the first fault. If the send to
  GitHub fails, the firing fails, and GitHub is sent the new page again at
  the next firing where the page is due. That is usually the next firing
  that finds the clock still failing. But if the reporter paged at once
  because it could not save the failed check, and none of that firing's
  saves kept the page's deliveries either, the record it finds next may be
  the one from before the fault: the count of failed checks then starts
  again, and GitHub is tried when the second failed check in a row makes the
  page due. That resend, and a resend to any other channel that missed the
  page, may or may not repeat the warning. It repeats it, on the same
  channels, when the record the reporter reads at that firing still shows
  the earlier close pending: a save that failed before it replaced the
  record leaves the earlier one in place. A save that failed only while
  flushing the folder to disk has usually already replaced the record, so
  the resend carries no warning, unless a power cut put the earlier record
  back. So act on the first page's warning and check the issue on GitHub.
  If the clock passes its check first and the reporter had saved that it forgot the
  earlier issue, nothing more is sent to GitHub and nothing is closed there:
  the earlier issue stays as it is. If that save failed, or every send of
  the page failed, the saved record may still name the earlier issue, and a
  later passing check may then close it. If
  the passing check itself was lost, the reporter may still see one
  continuous fault.
- a broken history at one link whose break changes kind closes the earlier
  kind's issue at the end of the firing that tells the new kind, with "the
  break at this link is now of another kind. A newer alert carries the
  current advice; this alert's advice no longer applies", and its refused
  close is tried again as below. A close tried again says what is true at its
  firing: "has cleared" once the chain is whole, that the alert is current
  again when its kind has come back (a fresh issue opens at the next
  firing), or only that an earlier close was pending; an issue keeps the
  closing comment posted first;
- a broken history that is whole again, a restored-log alert whose folder
  no longer holds a newer log, an incomplete-read page whose adapter record
  is gone (the read completed), and an unreadable-record notice whose record
  can be read again are closed at the very end of the firing that finds
  them so, after every page, and only once the reporter has flushed its
  state folder to disk, so the same fault arising again opens a new issue
  that notifies you. A folder that cannot be flushed also
  fails the save of the host clock record (`host-clock.json` sits beside
  the state file by default). If a failed clock check cannot be saved
  there, the reporter pages the fault immediately, even on the first
  failure. The firing still fails. What else shows it: the reporter's
  failure hook (`OnFailure=`) pages under the usual maintenance and paging
  rules, so a [maintenance window](#maintenance-windows) can hold that
  page; and the reporter that owns the outside heartbeat (Boost's; the
  others run with `TI_HEARTBEAT=off`) sends no ping at a failed firing, so
  Healthchecks pages only once its grace has passed. Another instance's
  failure shows only through its own failure hook.

  If power fails after a failed flush, or every save fails before the
  rename, the old phone records can survive. This applies to these four
  kinds, Flex and the summary notice. If the same fault returns under the
  same key before a firing records that it ended, the reporter can count
  it as already delivered. You may get no new message. The issue stays
  open. A disk that misreports a flush can still lose the rename
  (server.md, "What can still undo a correction").

  For the four forgotten kinds only, the reporter saves
  each such close as pending, without spending a try, before it saves
  that the fault has ended and before it asks GitHub to close the issue, so a GitHub set aside (a refused repeat count, or
  its token or settings missing) or a firing stopped part way cannot lose
  it. A history break whose kind changes saves the earlier kind's close the
  same way. That the fault has ended is saved before any close too, even
  when its close was already pending. If that save fails, the firing
  closes no issue of these four kinds: every page is still sent and says
  the state could not be saved, the firing fails, and the issues stay open
  for a later firing to close. Even if the fault returns before GitHub
  works again, the reporter closes the old issue at the end of the first
  firing in which it does, and the fresh issue opens at the next firing.
  For each of the four kinds, when the closing comment is first posted at
  a firing that finds the fault again, it says the alert is current again,
  not that it has cleared; a close tried again keeps a closing comment an
  earlier try already posted.
  If GitHub refuses a close, it is tried again at the end of each of
  the next firings, whether or not the fault is back; after 3 firings it is
  given up, and the fault's next incident opens a new issue that begins by
  naming the earlier one, left open, for you to close by hand. Only a close
  GitHub was asked to make and refused counts toward the 3; a firing in which
  GitHub could not be reached, or had no time left, does not. These four
  kinds of alert are the only ones whose close-retry records are acted on. A
  retry record in the state file that names any other kind of alert (an
  engine-state incident, say) is refused: it closes nothing, it is kept in
  the state file, the alerts are still sent, and the firing fails with "the
  close-retry record ... is refused" until the damaged record is removed, as
  the troubleshooting table says. A retry record of one of the four kinds
  whose count is 3 or more, which no firing writes (the record is dropped at
  3), is refused the same way (a count below zero or the largest number the
  reporter can hold instead sets the channel aside, as "The delivery rules"
  say): its issue is neither closed nor given up, even
  when this firing cleared the fault, and the firing fails with "its count
  ... is out of range, so it closes nothing". One limit: a damaged retry record of one of
  the four kinds is acted on like a real retry. It closes that alert's issue
  even if this channel never delivered the alert or its fault is back; the
  next firing then opens a new issue for the alert, so nothing goes silent.

**Design note: a resolved issue leaves the `alert` label.** When the reporter
resolves an issue it gives it the label `alert-resolved` and takes the `alert`
label off, so resolved incidents leave the reporter's list of at most 1,000
issues. The same step takes them out of every view, saved search or job that
selects issues by the label `alert`: any job that needs to find resolved
incidents (a triage job, say) must poll by `alert-resolved`, or by the hidden
key line and the issue's state, never by `alert` alone. An issue you close
by hand keeps the `alert` label, and counts toward the 1,000, until its alert
resolves, when the reporter swaps the label for `alert-resolved`; the issue of
a single-event alert keeps it until you remove it yourself.

An alert that reports a single event, such as one refused order, has nothing
that resolves it: its issue stays open until you close it yourself in the app
once you have read it. A close the reporter could not make, because GitHub
could not be reached, is tried again at the next eligible firing as described
above. Its closing comment is posted once, however many tries the close
takes. An issue with more than 1,000 comments is closed with no closing
comment, since the reporter cannot
read them all to see whether one is there; once the reporter has
closed it, it counts as done, and the alert's next incident opens a new
issue. That new issue names the earlier one and says why only while the
earlier issue still has the `alert` label (you closed it yourself and left
the label on); an issue the reporter resolved has lost the label, so the new
issue carries no link to it, and the closed issue is found by the label
`alert-resolved`.

If you close an issue yourself, the reporter leaves it closed. An alert that
goes on repeating after that, because it is not yet acknowledged in the
journal, neither reopens that issue nor opens another, and nor does a
first delivery the reporter tries again: its repeats still reach Pushover
and ntfy. Only once the alert has resolved (acknowledged, cleared or
recovered, as above; the reporter then adds its closing comment to your
closed issue) and then happens again is it a new incident with a new issue.
An issue whose `alert` label you remove, or that you delete, is out of the
reporter's sight: a repeat or reminder of it opens no new issue.

**If issues stop appearing.** ntfy still receives each alert, and Pushover follows the paging policy, but
a firing whose GitHub work failed ends with an error: the reporter's unit
fails, so you get its urgent `<host>: ti-reporter@boost.service failed` page,
and the same for each other account's reporter
(and its hourly reminders while every firing fails), and the firing sends no
outside heartbeat ping, so Healthchecks pages too if it goes on (rows below).
Expect both until GitHub recovers, or stop using the channel for now with a
systemd drop-in (the unit files themselves are replaced by every
`provision.sh services`, so never edit them): run
`sudo systemctl edit --drop-in=no-github-issues.conf ti-reporter@.service` (the
template, so it covers all three accounts' reporters, which all use the channel), put this in
the editor and save:

```
[Service]
ExecStart=
ExecStart=/opt/trend-investing/bin/ti-reporter -run-env /var/lib/trend-investing/engines/%i/run.env -journal ${TI_STATE_DIR}/${TI_RUN}.log -state ${TI_REPORTS_DIR}/%i.reporter.json -secrets-file %d/secrets -channel ntfy,pushover -summary -account %i -clock-check /usr/local/libexec/trend-investing/clock-check.sh -clock-state ${TI_REPORTS_DIR}/host-clock.json -gateway-owner boost -gateway-adapters ti-adapter-boost.service -gateway-instance-env /etc/trend-investing/gateway-%i.env -gateway-state ${TI_REPORTS_DIR}/host-gateway.json -cash-ledger /var/lib/trend-investing/flex/%i/cash-movements.jsonl -incomplete-read /var/lib/trend-investing/adapters/%i/pending.json.incomplete-read -units ti-engine@boost.service,ti-engine@trad-ira.service,ti-engine@roth-ira.service,ti-adapter-boost.service,ti-adapter@trad-ira.service,ti-adapter@roth-ira.service,ti-gateway.service,ti-gateway@trad-ira.service -resolve-units ti-data.service,ti-data@trad-ira.service,ti-data@roth-ira.service,ti-flex@boost.service,ti-flex@trad-ira.service,ti-flex@roth-ira.service,ti-memory.service,ti-gateway-guard.service,ti-cpu-steal.service,ti-network-watchdog.service -self-unit ti-reporter@%i.service
```

then run `sudo systemctl edit --drop-in=no-github-issues.conf ti-unit-failed@.service`
and put this in the editor for the failed-unit hook:

```
[Service]
ExecStart=
ExecStart=/opt/trend-investing/bin/ti-reporter notify-unit-failed -state /var/lib/trend-investing/reports/unit-failures.json -secrets-file %d/secrets -channel ntfy,pushover %i
```

(each copies the installed unit's `ExecStart=` line with `github-issues`
taken out of `-channel`; compare with `systemctl cat ti-reporter@boost` and
`systemctl cat ti-unit-failed@.service` first, because a later unit file may
differ). **Warning:** while these drop-ins exist they keep that exact command
over the unit file that every later `provision.sh services` installs, so a
newer release's changed command line is silently ignored. Remove them as soon
as GitHub works again, and before or right after any upgrade. To go back,
remove exactly these two files and nothing else (your other overrides stay;
`systemctl revert` would remove all of a unit's drop-ins):

```
sudo rm /etc/systemd/system/ti-reporter@.service.d/no-github-issues.conf
sudo rm /etc/systemd/system/ti-unit-failed@.service.d/no-github-issues.conf
sudo systemctl daemon-reload
```

`systemctl cat` shows the override while it is in place. If
`systemctl cat ti-reporter@boost` still shows one in
`ti-reporter@boost.service.d/no-github-issues.conf`, it was made by an earlier
version of these steps, for Boost alone: remove that file too
(`sudo rm /etc/systemd/system/ti-reporter@boost.service.d/no-github-issues.conf`,
then `sudo systemctl daemon-reload`). First read the run's error: a failed firing names `github-issues:` and why. The
usual causes are in the table "What can go wrong", below: the token expired or
was revoked ("GitHub answered 401 Unauthorized"), the token cannot write the
repository's issues ("403 Forbidden" or "404 Not Found"), GitHub was
unreachable, or `TI_GITHUB_ISSUES_TOKEN` or `TI_GITHUB_ISSUES_REPO` is empty
("reporter: the github-issues channel needs ..."). The alert is not lost: it
is sent again at the next firing, and an issue is made then.

**The token.** Create it once, and again when it expires:

1. On GitHub, open Settings, Developer settings, Personal access tokens,
   Fine-grained tokens, Generate new token.
2. Name it `ti-alerts`, set an expiry (90 days is a good length), and under
   "Repository access" choose "Only select repositories" and pick the one
   repository.
3. Under "Repository permissions" set **Issues** to "Read and write", and
   leave every other permission at "No access". (Metadata read-only is added
   by GitHub and is fine.) An issues-only token cannot read code, change
   settings or trade; if it leaks, the most it can do is write issues.
4. On the server, `sudo ti-secrets edit secrets.env` and fill in
   `TI_GITHUB_ISSUES_TOKEN=` (the token) and `TI_GITHUB_ISSUES_REPO=`
   (`owner/name` of the private alerts repository). **Do this before the unit
   files that name `github-issues` are installed** (`sudo deploy/provision.sh
   services`): the next firing uses the values. The reporter's unit and the
   failed-unit hook already name `github-issues`; there is no `-channel` to
   edit. Until both are filled in, the channel is set aside and every
   firing fails, sends no heartbeat ping (so Healthchecks pages you at
   Emergency) and the failed-unit page repeats hourly (the table "What can go
   wrong", below).
5. To rotate it, make a new token the same way, replace the line, and delete
   the old token on GitHub. Put a reminder in your calendar for its expiry:
   an expired token is a channel that fails every firing.

Never paste the token into an issue, a chat or the repository. The reporter
never prints it: it is removed from every message and issue.

## Alerts analysed by Claude

A job on the Mac mini reads each alert issue, asks Claude Code what
happened, and writes the answer as one comment on the issue, usually within
minutes of the issue opening. The comment says what happened, which rule
applied (the ADR or manual section), and which of three kinds it is: a
**code defect**, a **data problem**, or an **owner action**. For a code
defect it may also open a fix as a draft pull request. For an owner action
it says what you must do, and never does it.

**Two repositories.** The alert issues live in a **private** repository of
their own (the alerts repository, `-alerts-repo`); the code, and every fix
PR, stay in the public one (the code repository, `-code-repo`). Given only
one of the two settings, the job uses that repository for both. The
reporter's `TI_GITHUB_ISSUES_REPO` on the server must name the same private
alerts repository, so the issues the reporter opens are the ones the job
reads. A fix PR, being public, links its alert issue by the issue's full
address (`https://github.com/<owner>/<alerts-repo>/issues/<n>`), which only
you can open, and quotes none of the issue's text: its words are Claude's,
through the redactor.

**How it works.** launchd runs `ti-triage` every five minutes, as the
macOS user `ti-triage` (setup: `docs/runbooks/mac-mini.md`, "2. The alert
triage job"). Each run is one poll:

1. It first removes any gate run folder older than a day (left by a job
   killed during a check). Then it lists the alerts repository's issues
   with the label `alert`, then those with `alert-resolved` (an alert that
   cleared between two polls has swapped one for the other; "Design note: a
   resolved issue leaves the alert label", above; listing `alert` first
   means an issue relabelled between the two listings is in the second, and
   no other issue or pull request can fill a listing and keep an alert out
   of reach): the open ones, newest first, opened since the job was first
   switched on, and the closed ones only if they closed in the last 30
   days. Issues opened before the job was switched on are left alone, so
   switching the job on never sweeps up old incidents. Every poll lists all
   of them, every page; the job's state file records each issue it has handled (analysed,
   skipped past the daily limit, or failed), and an issue in that record is
   not read further. A listing read while the reporter relabels an issue can
   miss one (the pages of `alert` shift by one), so a listing is never taken
   as proof that an issue was handled: one it missed is not in the record,
   and the next poll lists and analyses it. An issue closed more than 30
   days ago is not listed, so it is not picked up again. The record of
   one handled notes when the issue was closed and when a poll last listed
   it (the job writes both each time it handles or lists the issue), and is
   dropped only once no poll has listed the issue for more than 30 days, so
   the state file stays bounded; a listing that merely omits an issue does
   not drop its record until then, and a record written before the job kept
   a listing time starts its 30 days at the next poll. Should an issue
   return to the listing, the job's own comment on it marks it handled
   before anything is spent (so an alert the job never reached in those 30
   days, the job off or failing throughout, is left for you, and so is a
   comment the job still owed it). More than 1,000 issues of one label in
   either set (open since the job was switched on, or closed in the last
   30 days) fails the poll whole: none is analysed from part of a listing.
   Issues closed longer ago do not count towards that 1,000, but GitHub's
   closed listing is ordered by last update, so an old closed issue edited
   recently is still read, and a separate backstop applies: a listing that
   runs past 100 pages of 100 (10,000 issues of one label and state) fails
   the poll whole. An issue GitHub lists without a state of open or closed,
   or a closed one whose last update is before its closing, fails the
   listing too: it is never taken as open or as proof the listing is
   complete.
2. It keeps only the reporter's own issues: opened by the reporter's GitHub
   user (`-alert-author`, by default the triage token's own user) and
   ending with the reporter's hidden key line. Anything else is never read
   further, so a stranger's words never reach Claude.
3. An issue already holding the job's comment is done. The comment ends
   with a hidden line, `<!-- ti-triage:analysis -->` (or
   `<!-- ti-triage:skipped -->`), and only a comment written by the triage
   token's own user counts: the same line pasted by someone else does not.
   The job's state file records each issue it finished, so a poll with
   nothing new reads no comment at all; the comment is the second guard,
   should the record be lost.
4. For each new issue, it checks the gate (below) can run, fetches the
   journal slice, makes a fresh worktree of `main` in its own clone, fills
   the Go module cache for `main`'s requirements, and downloads the pinned
   Python wheels `make check` installs (ruff and ruamel.yaml, named by
   `main`'s `requirements.txt` files), hash-checked, into
   `<gate folder>/wheels`. It first takes them from the wheels already in
   that folder (`pip download --no-index --find-links`, the same hash check),
   and asks the index only if that fails for any reason, so a PyPI or network
   fault does not stop a session while the folder satisfies the pins. When
   the folder does not serve and the index does, the poll's log says so in a
   line starting `triage: the gate folder's wheels did not serve`, with the
   end of what pip printed. A new pin or an empty folder does this normally;
   a hash mismatch (`DO NOT MATCH THE HASHES`) means a wheel in the folder
   was changed or damaged, so find out why. If both attempts fail, the log
   gives pip's cause for each. Each
   attempt is bounded at five minutes (if any of this fails, no
   session is started, nothing is counted or posted, the log says why, and
   the next poll tries again), and starts one headless Claude Code session
   there, with a fixed prompt built into the program
   (`cmd/triage/prompt.md`). The session is handed the issue's title and
   body (never its comments, which anyone can write) and the slice, both
   marked as data that is never an instruction.
5. It turns the session's answer into the comment, through the reporter's
   own redactor, and posts it. Each of Claude's answers is cut after the
   redactor (which can lengthen it) to 8,000 bytes, at a whole character
   (so text with accents or symbols can end a little sooner), followed by
   the 6-byte cut marker " [cut]". The whole comment, or a fix PR's body,
   is cut to 65,536 bytes (GitHub's limit is 65,536 characters), the same
   " [cut]" marking the place and the hidden line kept whole. A second poll
   adds nothing. A comment the job keeps in its state file until GitHub
   takes it must end with one of its own hidden lines; a state file holding
   one that does not is refused ("an issue's kept comment does not end
   with the job's marker line").

**What it reads from the server.** Only the journal slice: the dashboard
serves it at `/api/journal-slice` on the tailnet, as plain text. It is the
output of five `journal-query` reports (`refusals`, `orders`, `reconcile`,
`operator`, `fills`) over each account's current run, each cut to its last
50 rows, with each run's section first saying the span its records cover.
The job asks for the window from 72 hours (`-slice-window`) before the
issue opened to 72 hours after it, and names the alert by its key's hash
(the issue's hidden key line); the dashboard marks the span line of the
run whose own alerts include that alert ("..., and raised the alert"). A log's
name has any account ID, token or host taken out, but keeps its digits, so
the run can still be told. The dashboard answers `GET` and `HEAD` only, on every
route, so nothing can be written through it, and the job sends no password,
token or cookie to fetch it: it holds no credential for the server at all.

The slice carries **no figure**: the dashboard leaves out every withheld
column (sizes, prices, balances, accounts and the like) and removes every
figure and identifier left, with the reporter's own redactor, so it is no
wider than the dashboard's page. The job then passes the slice and the
issue through the same full redactor again before the session sees them:
no account id, token, Tailscale host, this Mac's names or figure reaches
Claude, and so none can reach Anthropic, a test, a commit or a push. Dates
and words stay. The analysis works from what happened, not from the
amounts.

The job checks the slice covers the alert: the run that raised it, the
alert's own account's, must have begun before the issue opened and reach
into the window; another account's run never counts. If it does not (the
run was replaced since, say, or the alert is not one a journal raises),
the session is told so instead of being
handed rows of another run, and the comment says "**Journal slice.** The
journal slice did not cover the alert's run and time".

**What the session and the gate can and cannot do.**

The session (Claude Code, as `ti-triage`):

- **Can** read and search the worktree, edit files in it, and ask for
  exactly `go test ./...`, `go vet ./...`, `gofmt -l .`, `git diff`,
  `git status`, `git log -n 100` and `git show`, with no other flag, each
  through the job's own program (`ti-triage tool go-test` and so on: the
  only command lines allowed). That program runs nothing itself: it sends
  the command's name, and nothing else, to the job over a socket in a
  folder only `ti-triage` can open, and prints the answer. The job,
  outside the session's sandbox, runs that name's fixed command: `go test`,
  `go vet` and `gofmt` in the gate (below), as `ti-triage-gate`, over a
  copy of the worktree as the session left it, its new files included;
  the four `git` commands itself, in the worktree, with git's system and
  global settings cut off and no hook or file-system monitor, so git runs
  nothing the session wrote. So no code the session wrote ever runs as
  `ti-triage`, the user that holds the Claude token. Which cancellations count:
  a command the session gives up on (Claude Code's own time limit for a
  command, or the session's deadline) while the session's own command
  (`go test`, `go vet`, `gofmt`) runs in the gate is an interrupted
  command, never a gate outage; it is stopped in the gate too, and the job
  does not keep the alert for a later try because of it. A cancellation seen
  before the launcher process (`sudo`) has been started, whether the
  command had not begun or starting it failed with the session already
  stopped, is an interruption too. Once that process has started, a
  cancellation does not excuse a command that left no launch mark: that is
  a gate outage. Any failure or overrun of a
  gate-side step is a gate outage, always, whatever the session did
  meanwhile: reading the objects and making the copy (with its archive),
  reading the ports in use, the launcher (`sudo`, `sandbox-exec` and `env`
  starting a command), and ending the gate user's processes after it. Each
  of the first two steps runs under a time limit of its own, 60 seconds,
  safely under Claude Code's default two-minute limit for a command, and
  does not follow the session's cancellation; a step inside another (the
  ports read for the copy) ends no later than the step around it. The
  `sudo` that starts the session's own command is part of that command's
  own time, not a step with a limit of its own. Nothing else is allowed,
  and in a headless session nothing can be asked: the web, every MCP
  server, `git commit` and `git push`, `go build`, `gh`, `ssh`, `curl`,
  `tailscale`, `sudo` and the like are denied.
- **Cannot** reach the network from any command it runs: every command
  runs in Claude Code's own sandbox (`--settings`: `sandbox.enabled`, which
  must be available or the session does not start, no command let out of
  it, no network domain allowed and no Unix socket but the job's, writes
  only in the worktree, reads under `/Users` denied but for the worktrees
  and the job's program, and the token folders unreadable). The session runs in a
  process group of its own, ended whole at its time or the job's stop. Its file tools cannot leave the
  worktree (`--restricted`, and reads outside the working folder are
  blocked). Your own Claude Code settings are not loaded.
- **Cannot** use a GitHub token, an SSH key, a git credential helper or an
  Anthropic API key: none is in its environment (`ANTHROPIC_API_KEY`,
  `ANTHROPIC_AUTH_TOKEN` and any key helper are cleared; git's system and
  global settings are cut off, so the macOS keychain is never asked; `gh`
  points at a configuration that does not exist).
- **Holds** one secret: the Claude token, in Claude Code's own
  environment, which is how it signs in and bills your subscription.
  Nothing the session wrote can read it: its tests run as
  `ti-triage-gate`, which cannot read another user's processes or files,
  and the only program the session's commands start as `ti-triage` is the
  job's own wrapper, which reads nothing and runs nothing (Claude Code's
  sandbox also unsets the token for it). What remains: Claude Code itself,
  and the model's own words, which the job passes through its redactor
  (the token's text is removed from everything it posts or pushes; an
  encoded copy of a token the model never sees is not a risk it can pose).
- **Never** performs an owner action. It has no way to: the job holds no
  SSH key and no login for the server, the broker or the secrets file, and
  the slice is read-only. An owner action is stated in the comment under
  "What you must do", in the runbook's words, and left to you.
- **Never** merges, marks a pull request ready, asks for a review, or
  mentions anyone: every `@` mention is taken out of what it writes, so it
  never calls `@coderabbitai` or `@greptileai`.

The gate (the code the session wrote, when the job tests a fix):

- **Runs** as a second macOS user, `ti-triage-gate`, with a group of its
  own (never the job's user, never root: the job checks), which cannot read
  `ti-triage`'s home or its token folder, through one fixed `sudo` rule,
  inside `sandbox-exec` with a profile that denies the network except
  loopback (so a test's own local servers work; DNS is denied too), and on
  loopback every port another program on the Mac listens on when the
  command starts and IB Gateway's and TWS's API ports (4001, 4002, 7496,
  7497); every Unix socket but those in its run folder and its run's own
  socket folder (`/tmp/tig-<run>`, named to the tests in
  `TI_TEST_SOCKET_DIR`), so no host service's socket under `/tmp` is in
  reach; every write outside its run folder and the shared temporary
  folders; and every read under `/Users` but its run folder, the module
  cache, the vulnerability database, the wheels, the golden folder and the
  Go toolchain. The ports in use are read again just before each command.
  What remains: a program that starts listening on loopback while a
  command runs (up to `-check-timeout`, 45 minutes) is not denied to that
  command; IB Gateway's ports are always denied, so what is left is
  whatever else you run on the Mac mini's loopback during a check.
- **Runs** over a fresh copy of one commit (a check's), or of the
  worktree as the session left it (the session's own `go test`, `go vet`
  and `gofmt`, in one run for the whole session, so its build cache
  serves its next command), which the gate user itself
  unpacks and makes a git repository, so git never refuses it as another
  user's; the job starts `sudo` from `/` and the gate user enters the copy
  (`env -C`), since the copy is the gate user's alone; never in the job's clone or worktree, with an environment the job builds whole: an empty home, the
  module cache read-only and offline (`GOFLAGS=-mod=readonly`,
  `GOPROXY=off`), Go's vulnerability database from a file, the wheels
  read-only (`TI_WHEEL_DIR`, so `make check` installs ruff and ruamel.yaml
  with no index, their hashes still checked; a missing wheel fails the check
  and the log names it), and no token of any kind. The wheels are fetched
  with the gate's own `python3` (the first on its PATH; none fails the
  preparation), so a platform wheel fits it. Afterwards every process the
  gate user still runs is ended
  (`pkill -KILL -U` with the gate user's own UID, the only target the job
  ever gives it, after `sudo -l` confirms the rule allows exactly that),
  the job checks with `ps` that none is left (a process still listed is
  sent the same `pkill` once more, then checked again), and the copy is
  removed. If they cannot all be ended, or `ps` cannot list them (it fails
  or runs out of time), the command does not count as passed: the gate is
  unavailable for that run, and for a session's own command the issue is
  tried again later, whatever the session answered.
- **Checks** exactly the tree that is pushed: the job writes the copy's
  archive itself from git's objects, file by file, so a `.gitattributes`
  the session wrote (`export-ignore`, `export-subst`) cannot leave a file
  out of the copy or change one. It writes each archive into a fresh folder
  of its own that the gate user can read but not change, and the run
  folder is sticky, so nothing the gate's code left there (a link where the
  archive was) can turn the job's write onto a file of the job's.
- **Cannot** reach either token, the network, the job's state, or the
  clone the job pushes from. If the gate user, `sandbox-exec`, the `sudo`
  rule or the gate's folder is missing or wrong, no session is started,
  nothing is spent, and the log says "gate unavailable"; the issue is
  analysed once the gate runs. If the gate cannot run a fix's red or green
  check (its run folder, the commit's copy, `sudo`, `sandbox-exec` or `env`
  failing, the check's program not on the gate's `PATH`, or the gate
  user's processes not all ended after it), that is the gate's failure,
  never the change's (each command marks itself started, as the gate user,
  just before it runs; one with no mark never ran): the issue is
  analysed again at the next poll, once; a second time, the analysis is
  posted with "No fix PR was opened: gate unavailable".

**What a comment holds.** "Triage", then **What happened**, **Which rule
applied**, **Kind**, then **Journal slice** if the slice did not cover the
alert, and for an owner action **What you must do**, or for a code defect
**Fix**. Every word Claude wrote goes through the same redactor as the alert
issues ("What is kept out", above): no secret, account id, token, Tailscale
host or figure reaches the comment; only dates and ADR numbers keep their
digits. The one thing not redacted is the link to a fix PR, which the job
builds from GitHub's own answer. Each of Claude's answers is cut at 8,000
bytes, at a whole character, followed by the 6-byte cut marker " [cut]".

**A code defect's fix.** Only for a code defect, the session may change the
worktree, tests first. The job then takes the change through the
repository's normal flow, mechanically, and opens it only if every step
passes:

1. Every changed file must be eligible: a fix is only `*.go` files under
   `cmd/`, `internal/` and `transport/`, and files under `docs/`; its tests
   only `*_test.go` files and `testdata/` fixtures under those folders. A
   change touching anything else (the Makefile, scripts, CI configuration,
   `.claude/`, `deploy/`, `go.mod`, `go.sum`) or holding a binary file, a
   link or an oversize file is not opened, and neither is one with no test
   or only tests.
2. It commits the tests alone, then the rest, as `TrendInvesting triage`.
3. **Red.** In the gate, at the tests' commit, it runs `go test -run` over
   the test functions the tests' commit adds. One of them must **fail by
   name**: a test that passes, a test file that does not compile, a
   failure of some other test, a timeout or a commit adding no test
   function is not red, and a build failure anywhere in the output counts,
   even one long before the end the job keeps. **Green.** In the gate, at the fix's commit, it
   runs `-check-cmd` (default `make check`), which must **pass**.
4. It checks the commits' messages, every path they add, rename or remove,
   and every added line (one whose own text begins with plus signs
   included) with the reporter's identifier rules, and pushes
   nothing that holds an account id, a token, a secret or a host name, or
   any binary file, which no line check can read.
5. It pushes the branch `triage/alert-<issue>` to the code repository
   (never forced, never to `main`) and opens a **draft** pull request into
   `main`, whose body links the alert issue and says the tests came first.
   The comment links it.

The draft then waits for you: mark it ready to start the review bots and
the merge gate as for any other PR, or close it. When any step fails, the
comment's **Fix** line says which, and nothing is opened.

**What it costs, and the cap.** A poll that finds no issue without its
comment makes no model call; it only lists issues on GitHub. Each issue gets
one session: the call is recorded in the state file, and synced to disk,
before it is made, so a run that dies during it does not make it again (the
issue then gets "triage failed: the analysis did not finish"). The one
exception is the job's own stop: a session ended by a SIGTERM or launchd's
`bootout` (an upgrade, say) leaves no comment, and the next poll analyses
the issue again, once; stopped a second time, it is spent (a gate that
could not run a fix's checks shares that one retry). A session is
bounded by `-max-turns` (default 60) and `-claude-timeout` (default 20
minutes). At most `-daily-cap` sessions (default 10) are made in a New York
day, counted on the day of each call, read once the session's preparation
is done, immediately before it starts; past it, each new issue gets the
comment "triage skipped: daily limit" once, and is never analysed later.
A session uses the Claude subscription of the login it is given
(`-claude-token-file`), never a pay-per-use key.

**Switching it off.** Create the file `OFF` in the job's folder, as the
`ti-triage` user: `sudo -u ti-triage touch /Users/ti-triage/triage/OFF`.
Every poll after that reads nothing, calls nothing and writes nothing, and
says "triage: off" in its log. Delete the file to switch it back on; issues
opened while it was off are then analysed (each within the cap). To stop
launchd starting it at all, `sudo launchctl bootout
system/com.trendinvesting.triage`; to start it again, `sudo launchctl
bootstrap system /Library/LaunchDaemons/com.trendinvesting.triage.plist`.

**Its log.** `/Users/ti-triage/triage/triage.log`. It holds errors and the
job's notices only: a poll that fails names the issue and why ("triage:
issue #41: GitHub answered 502 Bad Gateway"), and the next poll tries
again. A quiet log does not show the job is running (launchd's `print`
shows its last exit and runs), nor that nothing was analysed (the issues'
comments show that). Its rows are in "The triage job", below.

## Running the reporter

On the server it runs as `ti-reporter@boost.service`, started by its timer,
with (shortened; `systemctl cat ti-reporter@boost` shows the whole line):

```
/opt/trend-investing/bin/ti-reporter \
  -journal /var/lib/trend-investing/engines/boost/${TI_RUN}.log \
  -state /var/lib/trend-investing/reports/boost.reporter.json \
  -secrets-file %d/secrets -channel ntfy,pushover,github-issues -summary -account boost \
  -cash-ledger /var/lib/trend-investing/flex/boost/cash-movements.jsonl
```

`TI_RUN` comes from the engine's `run.env`, which systemd reads again at
every firing, so after a fresh run the next firing reads the new log. Before
the account's first run there is no `run.env`: the unit passes `-run-env`, and
the firing logs that it is waiting and skips only the reading of the log; the
channels, the trading units, the clock and its own failure page are handled as
usual, and the heartbeat is pinged when nothing is wrong. A missing or empty
`run.env` with a sign of a run (the reporter's `<account>.ran` marker or a run log in the folder) is an alert, a failed firing and no ping. The
state file is per account, not per run, so an alert already delivered is not
sent again from a later log. The reporter only reads the engine's directory
and writes only in `/var/lib/trend-investing/reports`. Check a run with
`systemctl status ti-reporter@boost` and `journalctl -u ti-reporter@boost`.
All three accounts' timers are enabled: `ti-reporter@trad-ira` and
`ti-reporter@roth-ira` run the same command for their own account, except that
they send no outside heartbeat ping, and one whose engine has never run only
waits, as above.

The `github-issues` channel runs on the server, as part of the unit above;
its two values, `TI_GITHUB_ISSUES_TOKEN` and `TI_GITHUB_ISSUES_REPO`, live in
the encrypted `secrets.env` (see "Alerts as GitHub Issues", above). Without
both, `github-issues` is set aside and the run fails.

Flags: `-journal` and `-state` are required; `-secrets-file` (a
`KEY=VALUE` file read for any secret the environment leaves empty); `-channel` (default `stdout`,
which is refused on its own, so always name a real channel); `-summary`
(also send the day's summary); `-date YYYY-MM-DD` (default: the latest day
whose session has closed in the log; a stated day whose session has not
closed is an error); `-benchmark` (default SPY); `-heartbeat-sessions`
(default 2 NYSE sessions with nothing written); `-account` (the systemd unit
instance name used to build the account's units, such as `trad-ira`; required
for momentum journals);
`-send-timeout` (default 30 seconds per send, with one unanswered request or
two slow or unsuccessful answers stopping a phone channel for the run, as described in
"Where alerts go"); `-repeat-interval` (default 30
minutes; how often an unacknowledged Degraded, Halted or reconciliation alert
that needs action is sent again; must be positive); `-ack-within` (default 10 minutes: how long
an order to be sent may go unacknowledged by IBKR, from its commit, before an
alert; it must be positive); `-cash-ledger` (the Flex reader's ledger of the
account's deposits and withdrawals, `/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl`,
the same file the reader writes; without it, or until the reader has written
it, the summary says the comparison assumes no transfer. It is accepted only
from the account's own folder, `flex/<instance>`, where `<instance>` is the
name of the engine folder the `-journal` is in; any other is not read, and
the summary says "ledger not accepted: it belongs to <x>, not <y>");
`-incomplete-read` (the account adapter's incomplete-read record,
`/var/lib/trend-investing/adapters/<instance>/pending.json.incomplete-read`,
read only; "What they read", above).

If it exits with an error, read it: it names the channel that failed or the
file it refused. Nothing is lost; the next run tries again.

### The reporter's memory

A firing reads the run's log as a stream and recovers it once, for the alerts,
the summary and the chain of earlier runs alike; an earlier run's log is read
the same way. It never holds the whole file in memory beside the records it
keeps, so its memory follows the records of the run, not several copies of
the log: a test pins its heap under twice the size of a large synthetic log
(about one and a quarter times when measured). Before this a firing held the
file whole and recovered it twice, a heap of about three times the log's
size: on the IRA's 36 MB log after a fresh run's warm-up the whole firing
peaked at about 240 MB, and a firing that landed on a busy moment on the 2 GB
server was the one the kernel killed, which paged as a failed unit. A read
that fails part-way through the log is refused as a journal that could not
be read, never as a log that does not verify, and the next firing reads it
again.
The log still grows over a run, so the records kept still grow with it; a
fresh run starts a new, small log. What is read, what is alerted and what is
refused (a damaged log, a line over the length a log line may have) are
unchanged. The dashboard streams the current run's log in the same way, and
still reads some other logs whole ("Running the dashboard", below).

## Running the dashboard

On the server it runs as `ti-dashboard.service`, with one set of flags for each
of the three accounts (Boost's are shown; `systemctl cat ti-dashboard` shows
the whole line):

```
/opt/trend-investing/bin/ti-dashboard \
  -engine-dir /var/lib/trend-investing/engines/boost \
  -cash-ledger /var/lib/trend-investing/engines/boost=/var/lib/trend-investing/flex/boost/cash-movements.jsonl \
  -incomplete-read /var/lib/trend-investing/engines/boost=/var/lib/trend-investing/adapters/boost/pending.json.incomplete-read \
  -data-job /var/lib/trend-investing/engines/boost=ti-data.service \
  -addr 127.0.0.1:8088
```

`-data-job` names the account's daily data job (Boost's `ti-data.service`,
an IRA's `ti-data@<instance>.service`), whose last run's time and result the
card shows ("The data job's line"). An account given none shows no line.

Port 8088 is the program's default, the unit's, and the one the Lightsail
runbook publishes to your tailnet (`sudo tailscale serve --bg 8088`). It reads
no secret and is given none.

Besides the page and `/api/summary.json`, it serves `/api/journal-slice`:
the output of `journal-query`'s `refusals`, `orders`, `reconcile`,
`operator` and `fills` over each account's current run, each cut to its
last 50 rows, as plain text, headed by the log's file name (never its
path) and the span its records cover (`## <log>: covers <first> to
<last>`). It takes an optional window, `from` and `to` as RFC 3339 times
(`?from=2026-10-19T15:00:00Z&to=2026-10-22T15:00:00Z`), and keeps the rows
of the days it touches; a malformed window is answered 400. It carries no
figure: withheld columns are left out and every figure and identifier left
is removed, as in an alert issue, so it shows no more than the page. It is
what the triage job reads ("Alerts analysed by Claude", above); like every
route, it answers `GET` and `HEAD` only. The tailnet's policy admits only
your devices and the Mac mini to it (`docs/runbooks/lightsail-deployment.md`,
step 12).

Alert unit names come only from engine folders directly under
`/var/lib/trend-investing/engines` or the root configured with `-engines-root`.
Relative paths are normalized first. For a standalone journal or an engine
folder outside those roots, alerts say "instance unknown: run the reporter
for the account to get the exact units" and give no unit-stop command. If approval from that history is blocked, they keep the refusal and the orderRef check, without units.
Boost keeps its own unit names when its deployment is known.

`-engine-dir` names the folder the engine keeps its logs in. On every request
the page finds the account's current run there, the newest link of the chain
of runs (ties decided by the rule the engine uses to find the latest run at a
start), so after a restart or an upgrade of the engine the next page load
already shows the new run. You never restart the dashboard to follow
the engine. (Restart it only to run a new build of the dashboard itself:
`provision.sh services` does that for you at the upgrade step of the Lightsail
runbook, which is why that step already ends with a dashboard restart.)

`-cash-ledger` names the Flex reader's ledger of the account's deposits and
withdrawals, read afresh on every request like the log. With one
`-engine-dir` the path alone is enough; with several, or with any
`-journal`, write each as `SOURCE=PATH`, where SOURCE is exactly the
`-engine-dir` or `-journal` it belongs to, for example
`-cash-ledger /var/lib/trend-investing/engines/trad-ira=/var/lib/trend-investing/flex/trad-ira/cash-movements.jsonl`.
A ledger that names no account given, or a second ledger for one account, is
refused at start: a deposit mirrored on the wrong account would misstate
both. A ledger is also accepted only from the account's own folder,
`flex/<instance>`, where `<instance>` is the name of the `-engine-dir` (for
a `-journal`, of the engine folder it is in), the layout the server keeps;
a ledger from another folder is not read, and the card says "ledger not
accepted: it belongs to <x>, not <y>". An account given no ledger is
compared assuming no transfer, and its card says so.

### The adapter's wait on the card

`-incomplete-read` names an account adapter's incomplete-read record,
`/var/lib/trend-investing/adapters/<instance>/pending.json.incomplete-read`,
the one the reporter pages from. It is written as `-cash-ledger` is
(`SOURCE=PATH` when there are several accounts), and the server's unit passes
one for each account. The page reads it on every request and never writes it.

- **An episode is open** (the record is there): the account's card and
  `/api/summary.json` say `waiting for a complete IBKR reading since <time>
  (<n> attempts, latest read <time>)`, from the first incomplete read, not
  only after the reporter's 60 minutes. The first `<time>` is the first incomplete read in UTC, as the
  card gives its other times, or "an unknown time" when the adapter marked the
  start unknown; `<n>` is the incomplete reads so far. `ti-adapter` shows as
  active meanwhile, but nothing is sent to the engine or IBKR
  ([IBKR adapter](ibkr-adapter.md), "What can go wrong"). The line does not
  mention that an order is due, when the adapter tries only three times in a
  row and then stops for a person.
- **How old the latest read can be.** The adapter's longest wait between reads
  is 30 minutes, so while it runs with its link up the latest read is at most
  30 minutes old, plus the time a read takes. An older one means the adapter
  has stopped, or it is running but cannot read: its link to IB Gateway is
  down, or the Gateway is in its nightly restart. Check which with
  `systemctl status ti-adapter-boost` (or `ti-adapter@<instance>`).
- **The record cannot be trusted**: the card says `adapter reading state
  unknown` with the cause. The record is there but cannot be read or is not
  the adapter's whole record, version 1, or the adapter's folder itself is
  missing or cannot be reached. A record is also accepted only from the
  account's own folder, `adapters/<instance>`, where `<instance>` is the name
  `-cash-ledger` is checked by; one from another folder is not read, and the
  card says `adapter reading state unknown (the incomplete-read record belongs
  to <x>, not <y>)`.
- **No record, in a folder that is there**: no line. The adapter removes the
  record when a read is complete and matched, and writes none at a start, so
  this is what a healthy adapter leaves; the reporter takes it the same way.

The dashboard does not ask systemd whether the adapter is running, so the
line speaks of the record alone. An adapter stopped by hand, or failed,
during a wait can leave its record, and the card goes on showing the wait,
with a latest read that only gets older, until the adapter runs again and
completes a read. No line does not mean the adapter is
running: a failed adapter is paged on its own ([server](server.md), "A failed
unit"). An account whose engine cannot be shown ("no run yet", "journal
unavailable") shows the line under that message. An account given no
`-incomplete-read` shows no line.

### The history across restarts

Every restart or upgrade of the engine is a new run with its own log, and each
new run's approval names the run before it and that log's final fingerprint.
The page follows those names back to the account's first run, checking each
log against the fingerprint the approval named, and draws the equity
comparison from the first run's first close: the chart, the returns since the
start and the "first paired point" date are the real first day, not the day of
the last restart. Everything else on the page (holdings, engine state, the
day's orders and fills, alerts, "Inputs not read") is the current run's, as
before. The daily summary the reporter sends follows the chain the same way.

Each earlier log must also be the same account's as the current one, so
another account's log never joins the history. For the reporter, an approval
naming an intact log of another account marks an account change. It sends one routine
note, `<account>: account changed`: "the equity comparison starts with this
run, the first on this account". The earlier log is still intact; nothing
needs restoring. The note goes to the routine channels, never
Pushover, and the reporter's saved delivery record keeps later firings from
sending it again. The daily summary includes that starting point and uses
only this account's runs. A missing or altered log still gets the existing
history-unavailable alert, even if the altered log now names another account.
This distinction applies to the reporter; the dashboard's history card still
shows its chain warning at an account boundary.

A run with no approval counts as a first run only in a dry run, whose first
run starts without one; in paper
or live a log with no approval states no starting book, so it is a broken
link. An earlier dry-run log holding nothing past its configuration is a
broken link too, since it cannot be told from a start cut short before its
approval was recorded.

The current run is different: no other log names it, so a current log holding
only its configuration is a run still starting (a dry run's first run waits
there for its first input). The equity card says "the run is starting; no
history yet", and nothing is alerted: there is nothing to restore (the daily
summary is not due until a session closes). In paper or live the engine
records the approval itself at once, straight after the configuration, so a
log that stays at its configuration is a start that crashed before its
approval was recorded: the card then says "the run started but recorded no
approval; if the engine is not running, resume it with its approval (see
"Restarting an engine")". Resume it with `-resume` and the `-approval` it was
started with ([restart](restart.md)).

The mode (dry-run, paper or live) may change along the chain: the engine
accepts a paper run approved against a dry-run log, and a live run against a
paper log, so such a link is followed and checked like any other and is not a
break. The equity comparison is one mode's, though: it holds only the runs in
the current run's mode, from the earliest of them since the last change of
mode, and the card and the daily summary say "history since <date>, the first
<mode> run" (the date that run started), so a dry run's or a paper run's
figures never join a live run's. If the mode changed and then came back (paper,
then live, then paper again), the comparison starts at the latest change: the
line says "history since <date>, the first paper run since the mode last
changed; the paper runs before that change are not included", and those
earlier paper days are left out.

The current run is the log no other log in the folder names as its previous
log, the newest link of the chain. The page finds it from each log's first
records, its configuration and approval, so it reads no more of the other logs
than that. The one exception is a tie: after a resume, the resumed run's log
and the log it copied begin with the same records, so neither names the other,
and the page reads both whole to pick the one the engine would. The copied log
is then kept and read again only when it changes, so after the first request
only the current log is read whole, and only while the tie lasts. An earlier run's log is read whole once,
for its fingerprint and its share of the equity history, and read again only
when its size or modification time changes; the current log is read afresh on
every request, as a stream, so the page's memory follows the records it shows
and not a second copy of the file. A read that fails or stalls part-way shows
"journal unavailable". If reading the first records fails while the page
looks for the current run, the next request retries even if the file's size
and modification time are unchanged. The triage job's extract of the
log (`/api/journal-slice`) still reads the log whole.

If a link cannot be followed (an earlier log is missing, was changed, is
another account's, records a reconciliation result as an input, which the
page and the reporter refuse in a current log too, or the approvals loop back on themselves) the history
never costs you an alert or a figure of the current run. The page still shows
the current run's holdings, engine state, alerts and day's figures; only the
equity card says "history unavailable: the chain of runs is broken between
<log A> and <log B>", naming the two logs the broken link joins, and draws the
comparison from the first intact run it includes, saying so (the first
intact run of the current mode, when the intact runs also cross a change of
mode). The reporter still sends every alert and the daily summary, whose
equity section gives that line and then the comparison over the intact runs,
"Equity vs SPY, from <log>, the first intact run it includes, <date> to
<date>, time-weighted: ...", the same figures the card shows,
and tells you of the break once, in a routine alert, "<account>: the history
of earlier runs is unavailable". If the break at the same link changes kind
(say a log that could not be read is found to repeat a key, or to record
a reconciliation result as an input, or a wrong backup is restored), the
new kind is told as a new alert, and the earlier
kind's alert for that link is withdrawn: its advice no longer applies, and
its issue is closed after the new alert is sent. Every such alert says so,
and one whose earlier log repeats a key, or records a reconciliation result
as an input, also says that any earlier restore advice for the link no
longer applies: do not restore over that log. The phone's line for one
whose earlier log records a reconciliation result as an input gives only
that stop, never the restore advice. If damage follows the committed
records of such a log (a final fragment longer than any line the engine
writes), the reason names both, and the stop still comes first. A
return to an earlier kind is told again. If the reporter cannot save its
state at that moment, the alert still goes out and says so, the reporter's
unit fails, and you should check the open issues by hand. A break at
another link (one that moved to a newer or older run) does not withdraw the
earlier link's alert; that one stays until the chain is whole.

What that alert tells you to do depends on the break, and the case that must
not be restored over comes first. If the reason says the earlier log repeats
a key, leave it exactly as it is and stop for a person: never restore over
it, edit, delete, resume, move or quarantine it (`docs/runbooks/durable-log.md`,
"A log that repeats a key"), since it is the evidence of the fault. The same
holds when the reason says the earlier log records a reconciliation result as
an input: the engine wrote that log that way, so a backup holds the same
input and no restore mends it. Leave it exactly as it is, never restore over,
edit, move or quarantine it, and stop for a person to investigate (AGENTS.md
rule 6); the alert gives no restore advice for it. If the
break is at a log itself ("broken at <log>", no earlier log named: its own
approval, its identity, no approval, or a current log that does not read),
keep that log unchanged and stop for a person ([restart](restart.md)); no
backup mends it, and the alert gives no restore advice. The one exception is
an IRA log whose run refused its approval and accepted none (below): follow
[restart](restart.md)'s row for that refusal. Otherwise, before any restart,
restore the named earlier log from a backup of it as the engine wrote it,
keeping its modification time and owned by `ti-trader`, and check with
`ls -l --time-style=full-iso` that it is older than the current log; if it
cannot be recovered, the history starts at the first intact run from then on.
Never put back a log moved into `quarantine/`. The phone page cannot tell
these cases apart, so after the every-alert opening it gives all three in that
order, shortened: the full text and this section carry the refusal exception,
the reconciliation-input case (the phone page's restore clause says "as the
full text says", and that full text gives no restore advice) and the restore
commands.

A log's own approval can break the chain too. The engine applies an approval
only as the log's second record, straight after its configuration, and a run
holds at most one ([restart](restart.md)). The chain follows an approval only
when the engine applied it. So a log is a broken link at that log when its
approval is anywhere else, or there is more than one, or one that does not
read, or one the engine did not apply. An approval the engine did not apply
is one that is:

- not recorded by the engine;
- not at input sequence 2 after the configuration at 1;
- of another configuration, strategy version or account;
- at a schema version this build does not read;
- carrying the other strategy's state;
- in a log whose strategy is neither Boost nor Momentum.

A Boost log holding an approval acceptance is a broken link too. So is an IRA
log whose run did not accept its approval. In each case the page and the
daily summary say "history unavailable: the chain of runs is broken at
<log>", and the log its approval names is never
read into the history. The alert gives no restore advice for such a break,
and the phone page's restore clause does not apply to it: no restore mends a
log's own approval.
Keep that log unchanged and stop for a person, as
[restart](restart.md) says for a log holding a misplaced or second approval.
One case has its own remedy: an IRA log whose approval is otherwise
well-formed (in its place, of its configuration, account and strategy, and
read by this build) but whose run accepted none, which the engine writes when
its run refuses the approval. The chain's reason then says so (`its run
refused its approval ... and accepted none`). Follow [restart](restart.md)'s
row for that refusal: check the log's identity first, then move it unchanged
into the quarantine folder and approve the run before it. An approval the
chain refuses for its place or its contents keeps "keep the log unchanged and
stop for a person", even when its run accepted none.
The chain does not check the Boost rules version: a chain of runs spans
rules versions, and every upgrade is a fresh run.

The remedy: restore the named earlier log from a backup of it as the engine
wrote it, beside the others, **keeping its modification time, and before any
restart of the engine**. The engine finds the latest run by modification
time, so a log restored with the time of the restore looks like the newest
run, and the engine's next start would take it for the latest run and ask you
to approve a new run against it. It must also be owned by `ti-trader`, the
user the engine, the reporter and the dashboard run as: run as root, `rsync -a`
and `cp -p` keep the backup's owner, and a log they cannot read is still a
broken link. Restore it with a command that keeps the time and sets the owner,
for example (the backup's path is yours):

```
sudo rsync -a --chown=ti-trader:ti-trader /path/to/backup/run1.log /var/lib/trend-investing/engines/boost/
```

or `sudo cp -p /path/to/backup/run1.log /var/lib/trend-investing/engines/boost/`
followed by `sudo chown ti-trader:ti-trader /var/lib/trend-investing/engines/boost/run1.log`
(`chown` leaves the time alone). Then check the times and the owner:

```
ls -l --time-style=full-iso /var/lib/trend-investing/engines/boost/
```

The restored log must be older than the current one, and its owner and group
must read `ti-trader ti-trader`, like the other logs. If it is not older, the page
shows "<restored log> looks newer than the current run <log>; fix its
modification time before the next restart" above the account's figures, and
the reporter sends that once in a routine alert, "<account>: a restored log
looks newer than the current run". Restore it again with `rsync -a --chown=ti-trader:ti-trader`
(or `cp -p` then `chown`) from the backup, or set its time back with
`sudo touch -d '<the backup's own time>' <restored log>`, where the backup's own time is the
modification time `ls -l --time-style=full-iso /path/to/backup/run1.log` shows for the backup
copy, for example `sudo touch -d '2026-10-01 12:00:00.000000000 -0400' <restored log>`. That
time must fall between the times of the logs on either side of it, so that the folder is in
its true order: list the folder sorted by time, oldest first, with
`ls -lrt --time-style=full-iso /var/lib/trend-investing/engines/boost/`, and check the
restored log stands where its run belongs, older than every log written after it, not only
the current one. Check again before you restart anything.

If the engine was already restarted after such a restore, it refuses to start
with "the approval in <file> names <current log>, but the latest earlier run
in <folder> is <restored log>; approve the latest run". **Do not approve the
restored log**: that would start a new run against an old one and leave the
runs after it out of the chain. Fix the restored log's time instead, with
`sudo touch -d '<the backup's own time>' <restored log>` (or
restore it again with `sudo rsync -a --chown=ti-trader:ti-trader`), check with
`ls -lrt --time-style=full-iso` that it now stands before every log written after it, and
start the engine again with the approval you already have, the one naming the
current log.

If you restarted the engine with `-resume` instead, after the same bad restore,
it refuses with "-resume names <current log>, but the latest run in <folder> is
<restored log>: only a crash is resumed, and the crashed run is the latest one;
resume that log, or start a fresh run with -approval". **Do not resume the
restored log either**: that would copy an old run's records into a new log and
continue from its state, leaving every run after it out of the chain. Fix the
restored log's time the same way first, then resume the current log again.

If it cannot be recovered, the history starts at the first intact run from
then on, and the page says so. Never put back a log the engine told you to
move into `quarantine/`: the engine reads every log in its folder at a start
and would refuse to start again. The earlier logs are never edited.

On the Mac:

```
go run ./cmd/dashboard -journal joint.log -journal ira.log -addr 127.0.0.1:8088
```

Repeat `-journal` for each account (it follows the chain of runs back from that
log), or give `-engine-dir` a folder of logs to show the current run in it. It will listen only on a loopback address
or an address this machine's own Tailscale interface holds (`tailscale ip`
prints it), so on the server it is reachable only over Tailscale. An address
that merely looks like a Tailscale one but belongs to another network is
refused.
Pages: `/` (the summaries, with each alert's full text under its title),
`/api/summary.json` and `/healthz` (which answers "ok"). Anything but a
read (GET or HEAD) is refused with "405 Method Not Allowed" and the text
"read-only dashboard". Every request reads and checks the log afresh. If a log
does not verify the page says "journal does not verify"; if it cannot be read
for any other reason (missing, not readable, a record that fails its checks)
it says "journal unavailable", even when that reason's text, such as a
record's ID, happens to contain the words "does not verify". Neither shows paths or figures. With several
`-journal` files one bad file blanks the whole page, not just its section. An
`-engine-dir` account's trouble shows on its own card, named for the folder
("<account>: journal unavailable", "<account>: journal does not verify", "no
run yet" or "recorded nothing past its header"; a log whose fingerprints fail
in its first records, read while the page finds the current run, is "journal
does not verify" too), and every other account still
shows in full. In `/api/summary.json` such an account carries only `Name`,
`Message` and, when the adapter's wait has something to say, `AdapterReading`: it has no `Summary` and no `Alerts`, so it cannot be taken for an
account with a zero balance.

### Reading the page

Nothing on the page can be clicked to change anything; the links only move you
around the page, to the two data pages, or switch the colours. From the top:

- **The header** says "Read-only" and holds the colour switch. Choose Light or
  Dark and the page reloads in that colour scheme (the address gains
  `?theme=light` or `?theme=dark`). With no choice the page follows your
  device's own light or dark setting. The choice lives only in the address,
  so it is not remembered: bookmark the address with the choice if you want
  it every time. The page runs no scripts and loads nothing from anywhere
  else.
- **The left column** lists each account with its engine state (normal,
  degraded or halted, written out as well as coloured; after a fresh run, the
  state its approval carried in force until a later engine-state record
  changes it; for an IRA, only an approval its run recorded accepting, and
  "journal unavailable" when that record is missing or does not fit) and links to
  `/api/summary.json` and `/healthz`. On a narrow screen it moves above the
  rest.
- **The row of figures** gives each account's net liquidation (what the
  broker says the account is worth) and its engine state. Click one to jump to
  that account.
- **One section per account.** An IRA with dividends skipped for want of an
  exchange rate opens with that card (below). Then comes the equity comparison,
  followed by the costs card ("Costs: commissions, fees and interest",
  below) and the change-between-paired-points card. Then come the day's holdings, the targets the strategy decided, the
  orders, the refusals, the fills, and, only on a day that has them, the sales
  back to 98% that were withheld and the trades skipped. "Inputs not read"
  appears when the program left out an input that failed its checks. The
  account's alerts close the section.

  The dashboard and the reporter build that list by the same rules from the
  same journal, so it holds every alert the journal raises by itself: the
  engine's incidents, sells unfinished or ended with shares unsold, each IBKR
  report the engine did not read or refused, on Boost's account each clearance
  of yours it did not read or refused, and each order sent that IBKR has not
  acknowledged. Some things differ from what is
  sent to you. An order not acknowledged is listed from the moment it is
  committed, while the reporter pages only after `-ack-within` (10 minutes):
  so a new order can show here briefly with no page, and it leaves the list
  once the log holds IBKR's report on it, its retirement, or your clearance of
  it (`operator rebalance-cleared`), if the engine accepted that clearance. A
  clearance the engine refused takes nothing off the list. On a momentum
  account a refused clearance raises no alert: the engine writes a `.refused`
  note saying why and prints the reason in its log
  (`journalctl -u ti-engine@<instance>`; [operator](operator.md)). Check that
  note, not this list: an order IBKR had already acknowledged is not listed
  here whether or not the clearance was accepted. If IBKR later
  reports on an order you cleared, that report is listed as one the engine did
  not read. Compare the commit time in its text with the clock. The notices that an order was since
  acknowledged, or was retired, are only sent, never listed here. And alerts
  the reporter raises from the server itself (a failed unit, IB Gateway, the
  heartbeat) are not in the journal, so they are not here either. If the
  order records cannot be read the list says so, as an urgent alert; it is
  never just left empty.

**The equity card** compares your account with SPY over every date on which
the program has both your account's value and SPY's close (a *paired day*).
How the SPY side is built is in "How the comparison with SPY works", below.
From the top:

- **The verdict**, one line in words: "Beating SPY by 1.3 points since
  2027-03-01", "Behind SPY by 0.8 points since 2027-03-01" ("1.0 point"
  when it is exactly that), or "Level with SPY since 2027-03-01" when the
  two returns are less than 0.1 point apart.
  The date is the first paired day. It is green with an up arrow when you are
  ahead, red with a down arrow when behind, and plain with "=" when level, so
  colour is never the only cue. Beside it, the **dollar gap**: your net
  liquidation less the SPY shadow account's value on the latest paired day.
  When your recorded withdrawals took the SPY shadow account to zero, the
  verdict stays (it does not depend on the shadow's dollars) but the dollar
  gap and the dollar line are replaced by a sentence saying so (below).
- Your net liquidation and when it was read, then settled and total cash when
  the snapshot states them.
- The three chips: your time-weighted return, SPY's, and the difference
  between them in points (the number the verdict rounds).
- **The dollar line**: "Account 16000.00 · SPY shadow account 16000.00 · gap
  +0.00 on 2027-03-04", what each is worth in dollars on the latest paired
  day.
- The whole-period and the latest-day changes in words. The day's change is
  from the paired day before to the latest, with any transfer that day taken
  out.
- A line chart of the two time-weighted growth lines, each the growth of the
  starting balance, rebased to 100 on the first paired day, so a deposit or a
  withdrawal does not bend either line. Your account is the solid line with
  circles, SPY the dashed line with squares, so the two can be told apart
  without colour. The figures at the right-hand end are where each line
  stands on the latest paired day, which can be older than today when
  today's snapshot or close is missing; the dates under the chart are its
  first and last paired dates. The chart spaces paired dates evenly, by
  paired point and not by calendar, so a missing day leaves no gap.
- The number of paired points, the first and last dates, then one sentence
  saying exactly what is counted (below).
- The first, previous and latest points with your net liquidation and SPY's
  close (the price as quoted), and what the SPY shadow account is worth.

**The change-between-paired-points card** draws, for each pair of consecutive
paired dates, a pair of bars: your account's change on the left and SPY's on
the right, each time-weighted, so a deposit is not drawn as a rise. A bar is the change from one paired date to the next, which can
span several sessions when a snapshot or close is missing, so it is not always
one day's move. Like the line chart, it spaces paired dates evenly, by paired
point and not by calendar. It shows at most the most recent 120 changes (121
paired points), so the bars stay wide enough to see; the dates under it are
the first and last of those points. Bars above
the centre line are rises and bars below are falls, on one scale that is
printed at the top and bottom. Your account's bars and SPY's are in the
account and benchmark colours and are told apart by position, left and right;
the sign is whether a bar sits above or below the centre line. Green and red,
with up and down arrows, appear only on the return chips above the line chart,
and are never the only signal there either.

If there are fewer than two paired dates, for example early in a run, a chart
cannot be drawn. The card says "The chart needs two paired points" instead of
drawing something misleading.

### How the comparison with SPY works

The question the card answers is: **would the same money have done better
in SPY?** "The same money" means the balance you started with and every
deposit and withdrawal you made since, each at the moment you made it.

**The SPY shadow account.** On the first paired day the program imagines a
second account holding your whole net liquidation in SPY at that day's
closing price. From then on:

- each deposit you make buys SPY in the shadow account for the same amount,
  and each withdrawal sells SPY for the same amount, at the official close of
  the New York day the transfer is dated (IBKR usually dates a transfer by
  its day alone; that day's close is used). A transfer dated on a weekend or
  holiday is mirrored at the next session's close. If that session has no
  account point, the shadow still mirrors it at that session's close, in
  session order; only the account return counts it at the next paired close
  ("Reading the figures", below). A transfer on or before
  the first paired day is already in the starting balance;
- SPY's dividends are reinvested in SPY on their ex-date. This comes from
  the split- and dividend-adjusted price the market-data job records
  ([market data](market-data.md), "Adjusting"): its day-to-day ratios are
  exactly SPY held with each dividend bought back in SPY.

Fees, commissions and interest are not mirrored: they are part of running
the strategy, so they stay in your account's own result.

The shadow account cannot sell SPY it does not hold. If a withdrawal is
larger than the shadow account is worth that day (your account did much
better than SPY, then you took most of it out), the shadow account stops at
zero on that day. A withdrawal of exactly its value does the same. The
verdict and the time-weighted returns are still shown, because they do not
depend on the shadow's dollars, but the dollar gap and the dollar line are
withheld and replaced by "the recorded withdrawals reached or exceeded the SPY shadow's
value on <date>; dollar figures are not meaningful after that day". The
shadow account restarts at the next deposit you make: that deposit buys SPY
at that day's close, the dollar figures return from that day, and the
sentence becomes "the recorded withdrawals reached or exceeded the SPY shadow's value
on <date>; dollar figures restart from <date of the deposit>". The restarted
shadow holds only what you deposited since, so its dollars stand for that
money, not for the original starting balance.

**Time-weighted returns.** Both percentages are time-weighted: each stretch
between paired days counts only the market's move, with the money you added
or took out that day removed, and the stretches are multiplied together.
That way a deposit is never a gain, a withdrawal never a loss, and the two
returns compare fairly whatever the size or timing of your transfers. The
dollar line shows the other view, what each account is actually worth; the
two can disagree in sign when a large deposit came just before a fall or a
rise, which is why both are shown.

**What the sentence says.** It states exactly what is counted:

- "SPY with dividends reinvested" when every day-to-day step of the period
  uses the adjusted price; "SPY price return only for <from>–<to>; dividends
  reinvested for the rest" when some steps do not, naming each stretch that
  is price only (more than one is listed, "a–b and c–d"): a stretch of bars
  of the older form, or the one step where the adjusted price's base
  changes, at a fresh run with another warm-up start, since levels on two
  bases cannot be compared; and "SPY price return only: dividends not
  counted" when no step uses it;
- "SPY close on <date> is not positive: that session is left out" for a
  close that cannot be a price; the step runs from the session before it to
  the one after;
- "your deposits and withdrawals mirrored as recorded by the Flex reader (N
  in this period: X in, Y out)" when the ledger was read, followed by how far
  the reader has recorded: "transfers recorded through <day>", the
  `covered_to` of its status file beside the ledger
  ([reconciliation](reconciliation.md), "The status file"). The reader runs
  each weekday morning (5:30 New York, again at 6:30 and 7:30), and IBKR may post a
  day's transfer only after its own end-of-day processing, so when the summary's day is later
  than that it adds "deposits or withdrawals from the last two trading
  sessions may not be recorded yet; a transfer appears in the summary two
  trading sessions after it posts (a Friday transfer on Tuesday's)". A
  transfer posted on day D is in the statement the reader reads the morning
  after it, or the morning after the next session at the latest, after that
  day's summary is sent, so the summary two sessions after D is the first
  that is sure to include it. A session is a
  New York Stock Exchange trading day: weekends and exchange holidays are not
  sessions and are skipped, so a Friday (or weekend) transfer is in Tuesday's
  summary, a Thursday one in Monday's, and one posted before a holiday waits
  for the extra session. When the status file gives no
  `covered_to` (no reading yet, or the last one running or set aside) it
  says "how far the Flex reader has recorded is not known; deposits or
  withdrawals from the last two trading sessions may not be recorded yet". A
  reading that found no transfer writes no ledger; its status file still
  counts, and the ledger is taken as read and empty;
- "ledger not accepted: it belongs to <x>, not <y>; the comparison assumes
  none ..." when the ledger named is in another account's folder;
- "deposits and withdrawals not yet recorded: the comparison assumes none,
  so money you add or take out counts as the account's own gain or loss"
  when no ledger is given or the reader has not written one yet, and
  "deposits and withdrawals not readable (<why>): the comparison assumes
  none ..." when it exists but cannot be read. A transfer then shows as the
  account's own gain or loss until the ledger is read: the comparison never
  silently assumes none.

**A worked example** (made-up numbers). You start on Monday 2027-03-01 with
10,000.00, all in SPY at a close of 100.00, so the shadow account holds 100
shares.

| Day | What happens | SPY close | Your account | Shadow account | Your return | SPY's return | Verdict |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Mon 03-01 | Start | 100.00 | 10,000.00 | 100 shares, 10,000.00 | | | |
| Tue 03-02 | SPY rises 10% | 110.00 | 11,000.00 | 100 shares, 11,000.00 | +10.00% | +10.00% | Level |
| Wed 03-03 | You deposit 5,000.00 | 110.00 | 16,000.00 | buys 45.4545 shares: 145.4545 shares, 16,000.00 | +10.00% | +10.00% | Level |
| Thu 03-04 | SPY goes ex-dividend, paying 1.00 a share | 109.00 | 16,000.00 | the 145.45 paid buys 1.3344 shares: 146.7889 shares, 16,000.00 | +10.00% | +10.00% | Level with SPY since 2027-03-01, gap +0.00 |

On Wednesday your account jumped from 11,000.00 to 16,000.00, but 5,000.00
of that is your own money: the time-weighted return takes it out, (16,000 −
5,000) / 11,000, no change that day, so you are still +10.00%. Had the deposit
been counted as a gain, the card would have said you were up 60% and beating
SPY by 50 points. On Thursday SPY's price fell by the dividend it paid, 110.00
to 109.00; your account, holding SPY, received the cash, so its value did not
move. Counted as price only, SPY would show +9.00% and the card would say you
were beating SPY by 1.0 point; with the dividend reinvested SPY's holder is
level too, and the verdict says so.

### Costs: commissions, fees and interest

**In short: nothing to do.** The costs card, under the equity comparison,
adds up what the account has paid IBKR, so you can see what trading and
borrowing cost. Its table has one column for the **month to date**, one for
the **year to date** and one **since the start** (the account's first
recorded day), and one row each for:

- **Commissions**, what IBKR charged for each trade;
- **Fees**, such as market-data or other fees IBKR posts to the account;
- **Interest paid**, the interest on money borrowed on margin;
- **Interest received**, the interest IBKR pays on cash, which is money *in*;
- **Net cost**, the first three less the fourth: what the account paid in all.

Under the table, one sentence says what the net cost since the start is as a
share of your **average net liquidation** (the mean of the account's recorded
net liquidations from its first day to the summary's day, one a day; a day
whose reading after the close could not stand for the close is left out, not
filled with another day's figure), and a second says
exactly what is counted and what may be missing. The reporter's daily summary
carries one line, "Costs this month: commissions X, fees Y, interest Z", where
Z is the interest paid less the interest received. The dashboard's
`/api/summary.json` carries the same block under `Costs` for each account
(`Month`, `Year` and `Since`, each with `Commissions`, `Fees`, `InterestPaid`
and `InterestReceived`, and `Share` of `AverageNetLiquidation`).

If the reporter cannot read a broker snapshot, it leaves the matching
account snapshot out of both the average and the closing values used for
returns. The IDs must match the same batch in the same run, so a standalone
urgent snapshot leaves both figures unchanged.

**Where the figures come from.** Commissions on trades come from the
account's own record: IBKR reports each execution's commission, and the
engine's log keeps it with the fill, so every fill from the account's first run
on counts. Fees and interest, and any commission IBKR posts to the account
without a fill (an adjustment), come from the **costs ledger**, which the Flex
reader writes beside the cash ledger each weekday morning
(`/var/lib/trend-investing/flex/<instance>/costs.jsonl`; the reconciliation
chapter, "Deposits and withdrawals, read from IBKR", says how). The reader
cannot see the engine's log, so it writes every commission IBKR posts, and
the reporter and the dashboard do the matching:

- **A commission is counted once.** A commission posting whose IBKR ID is a
  logged fill's execution ID, or a correction of that execution (IBKR keeps
  the first part of the ID and changes the last), is that fill's commission
  and is left out of the ledger's total; and a fill logged again as a
  correction of the same execution is counted once, at its latest
  revision (the higher last part of the ID, whatever order the log holds
  them in). A commission adjustment under a numeric ID cannot be matched to
  an execution, so it is counted as an adjustment (an assumption, reconciliation
  chapter). A cost IBKR restates counts once, at its latest value (a cost
  restated to zero counts as reversed), and the text counts every restatement
  ("N restatement(s) by IBKR (latest <day>)") and says how many the last
  reading recorded. The text under the table says how many postings were left
  out. IBKR's Cash Transactions normally holds only "Commission
  Adjustments", under IBKR's numeric transaction IDs, so the per-trade
  commissions come from the fills; the matching is **an assumption until the
  first live statement is checked** (reconciliation chapter, "The reader
  writes every commission, and the reporter counts each once").
- **Only this account's folder is read.** As for the cash ledger, a costs
  ledger in another account's folder is not read ("not accepted"), and
  nothing from it is counted.
- **A day after the summary's is never counted**, so an earlier day's summary
  does not change when the ledger grows. A cost, and a fill's commission,
  is dated by its New York day for the month and year, the day the first
  run's approval cut-off is read by, so a fee IBKR posts at 8:30 p.m. New
  York on the last day of a month is that month's, as on IBKR's own
  statement.
- **Costs before the account's start are not counted.** The reader writes
  none dated before the New York day you approved the first run: they belong
  to the account before the book you stated.
- **Only US dollars are added.** A posting in another currency is not added;
  the text says how many.

**What may be missing, and how it is said.** IBKR's report lags: a posting of
day D is in the statement read the morning after it, or the morning after
the next session at the latest, so the
last two sessions' costs may not be there yet (the text says so, and says
"costs recorded through <day>"). Until the Flex reader has written a costs
ledger, the card shows the commissions on fills only and says "fees and
interest not yet recorded by the Flex reader"; the daily summary's costs line
ends with the same words in brackets. The costs are read in their own step,
so they can be set aside while deposits and withdrawals are still recorded;
whenever the costs reading is not "read", or has fallen behind (more than
two sessions after "costs recorded through <day>" and before the summary's
day: the reading of the session before covers to the day before its
statement's last day, so a nightly reader is never behind), the line ends "(costs incomplete: the
Flex reader is set aside as of <day>)", "(… is behind as of <day>)" or
"(… the Flex reader's reading of <day> did not finish)", and the card says the
same: the figures are then partial. A ledger that cannot be read, or that
belongs to another account, is named the same way; the commissions on fills
are still counted. A fill that did not read is counted as an input not read, not
here, and the text says how many commissions are therefore left out.

**A worked example** (made-up numbers). In March 2027 the account is worth
about 10,000.00 all month. On the 3rd it buys, and IBKR charges 1.25 for the
trade: the fill in the log carries 1.25, and the reporter counts it from the
fill (the Flex reader's statement normally has no posting for it, an
assumption until the first live statement is checked). On the 10th IBKR posts a market-data fee of
-10.00, on the 12th interest paid of -3.21 (a short margin loan) and on the
12th interest received of 0.42. The month's column reads commissions 1.25,
fees 10.00, interest paid 3.21, interest received 0.42, net cost 14.04, and
the daily summary's line reads "Costs this month: commissions 1.25, fees
10.00, interest 2.79". If this is the account's first month, the net cost
since the start is 14.04, 0.14% of an average net liquidation of 10,000.00.
Had IBKR also listed that commission in Cash Transactions under the
execution's ID, the matching would leave it out, rather than show 2.50 and
15.29.

This card changes no order and no limit; it reports. It is also why the cash
checks have less to allow for: a fee or an interest posting is now recorded
(next to the deposits and withdrawals), though the daily bound on cash drift
is unchanged (reconciliation chapter, "Deposits and withdrawals, read from
IBKR").

### Dividends skipped for want of an exchange rate

**In short: nothing to do unless the card lists a dividend you hold or want ranked.**
An IRA's data job converts a dividend paid in another currency to dollars at
the European Central Bank's reference rate ([market data](market-data.md)).
When it has no usable rate (the currency is not one the bank publishes, or
there is no rate within five days of the ex-date), it never guesses: it leaves
that dividend out of the stock's price history and records the skip. The
dashboard shows each one on the IRA's card under **Dividends skipped for want
of an exchange rate**, in a table of the **ticker**, the **ex-date** (the day
the stock began trading without the dividend), the **currency** and **why**
no rate was usable. A ticker that is not a plain ticker shows as
`[nonstandard ticker]`, and different stocks can share that label. Two rows
that look the same are two skipped dividends, never one skip counted twice:
two stocks sharing the label, or one stock's ordinary and special dividend on
the same ex-date in the same currency (a plain ticker can show this too). Find
them in the recording by ex-date and currency ([market data](market-data.md)). A
run with no skip shows no such card at all.

A skipped dividend leaves a step in the stock's adjusted prices on its
ex-date, so the strategy's rule leaves that stock out of the rankings that
reach the step until its window of closes lies wholly after it (the strategy's
own chapters, [momentum](momentum.md)). Nothing is bought or sold because of
it, and no alert is sent.

The heading carries the session the list is as of, so a list the data job
has stopped refreshing (its firings failing for days) is visibly dated. A
currency the bank does not publish never gets a rate, so its row can stay on
the card for the life of the run.

The list is the newest data run's: the data job replaces the file each time
it writes a stream, and removes it when the run skipped nothing, so a skip
goes from the card once its rate is recorded. If the card says the skip record
cannot be read, a line of the file is not one the dashboard knows, or the
file is unreadable to `ti-trader`; treat it as "some skips may not be shown"
and look at the data job's log (`journalctl -u ti-data@<instance>`), whose
line "excluded <ticker> from ..." names each one too.

## What the summary shows, and its limits

### Which days get a summary

A fresh run first replays the older market days it needs to warm its
indicators (the one-time warm-up). Those days close in the log before the
run's declared start, the `TI_AS_OF` time in `run.env`, and the run trades
none of them. The reporter reads that start from the run's own log (the
time of the strategy configuration the engine records first), so it needs no
setting of its own. It sends **no summary for a day that closed before the
start**, however many of them the log catches up on between two firings. The
first summary is for the first session that closes at or after the start,
and it is sent once; later days follow as usual. If the log has not yet
reached that session, nothing is sent and the reporter simply waits.

### An IRA's summary

The IRA summary shows net liquidation and the snapshot's date and time,
settled cash, total cash (including unsettled proceeds), and every holding:
the stock book of up to 25 names and any SPY, IEF or SHY fund holdings. The
targets list each name's total target weight, followed by that day's orders
and fills. These are the recorded account figures, not a book reconstructed
from marks or targets. A newer snapshot that fails validation, names another
account or does not follow the last accepted snapshot replaces none of them.

### The data job's line

Each account's summary has one line for that account's daily data job
(Boost's `ti-data.service`, an IRA's `ti-data@<instance>.service`; [market
data](market-data.md), "The daily data job"), placed after the clock check.
The reporter asks systemd about the job's last run when it builds the
summary, and reads that run's own journal lines for the stream file it
printed. The line says one of:

- `Data job (<unit>): last run ended <time>, succeeded; its stream file holds
  sessions through <date>`: the run ended well, and the newest session in the
  file it wrote (or found already written) is that date. A catch-up file
  holds every session it missed up to that date.
- `... succeeded; it wrote or found no stream file ...`: the run ended well
  and its journal lines name no stream file, which is what a quiet wait for a
  session not yet served, or for the account's first run, looks like.
- `... succeeded; the sessions it recorded are unknown ...`: systemd says the
  run ended well, but its journal lines could not be read, held no line from
  that run, or named a stream file whose date is not a real date.
- `Data job (<unit>): last run ended <time>, FAILED (systemd: result <result>,
  exit status <n>); journalctl -u <unit> gives the reason`: the run failed.
  Its page was sent when it failed; this line only reminds you of it.
- `Data job (<unit>): no run recorded since the server last started`: systemd
  keeps no runs from before a restart, so this appears after a reboot until
  the job's next firing.
- `Data job (<unit>): a run is in progress, started <time>`.
- `Data job (<unit>): the unit is not loaded (systemd LoadState "<state>");
  not shown as success`: systemd does not have the unit loaded, for example
  it is not installed (`not-found`) or is masked. Install or unmask it
  ([server](server.md)).
- `Data job (<unit>): last run unknown (<why>); not shown as success`:
  systemctl could not be run, or answered something that is not evidence (an
  undefined state, no load state, a missing result or exit status, a time it
  could not read). The run is never shown as a success then.

The line is for information only. Reading it never fails the firing, sends
no page and never holds back the heartbeat; the data job's failure pages
exactly as before ("The reporter itself", the row `<host>: <unit> failed`).
A reporter shows the line only for its own account's data job, and only when
that job is among its `-resolve-units` (on the server it always is).

Each account's dashboard card shows the line for the unit its `-data-job`
names ("Running the dashboard"), read afresh on every request, but from
systemd alone: the card says when the last run ended and whether it
succeeded, and for a success it says `succeeded; the sessions it recorded are
not shown here (the daily summary has them)`. The dashboard unit has no
journal group, because a service that listens on the network should not be
able to read every unit's journal; the newest session is therefore unknown on
the card by design, and the reporter's summary (above) is where it is shown.
The failed, no-run, in-progress, not-loaded and unknown lines are the same as
the summary's. A unit that is not the account's own is not asked about: the
card says `last run unknown (the unit is not the data job of <instance>,
<unit>); not shown as success`. Like the summary's, the card's line is
information only and pages nothing.

### Reading the figures

- Holdings come from the broker's account snapshot.
- Each released order says "released (send requested)" or "released (not
  sent)". The engine records a release before it sends, so a release is only
  possibly sent; the summary does not yet say a broker confirmed it. A dry-run
  releases orders without sending them.
- An order whose retirement the engine applied is listed as retired, with the
  recorded reason: `session over` (the adapter recorded that the order's day
  ended; for Boost this does not show the order stayed off IBKR) or `owner
  retired` (you retired it). For the Traditional IRA
  (Momentum) the line says "retired without being sent". For Boost, or for a
  run whose strategy the summary does not know, it says "retired, may have
  reached IBKR: check IBKR open orders and executions by orderRef before
  acting", as the routine "order ... retired" message does: a broker listing
  the summary does not read may have named the order, so the line never says
  it was not sent ([order lifecycle](order-lifecycle.md)). Check IBKR by
  orderRef before you act on it, and never approve a fresh run from this line;
  heed any page saying approval from this history is blocked. The dashboard's
  Orders card says the same. The dashboard shows the log's latest day, so a
  retirement recorded on an earlier day, say before a listing that could name
  the order, is only in that day's own daily summary.
- If IBKR also reported on a retired order by the end of the day its
  retirement was recorded, or if the log holds a report from IBKR that names
  no order readably, or names one no order released before it carries,
  recorded after the order's release and by the end of
  that day, and so may be about it, the retirement was wrong or may have been:
  the line then says "released (send requested)" and "retired as session
  over, but IBKR reported on it: check IBKR", for Momentum too. The urgent
  "venue report ... not read" page comes with it, whether or not the report
  matches the order as released, except for a report that can be read and
  names an order not released before it: that one raises no page (outside a
  Boost dry run), so this line and the retirement notice are the only word
  of it. Such a report recorded before the order's
  release cannot be about it and leaves the line as it was.
  A retirement the engine
  refused, such as one of an order IBKR had already reported on, changes
  nothing: on the release's day the order still says "released (send
  requested)", and a refused retirement on a later day adds no line for it to
  that day's summary. Only a later retirement the engine applies lists the
  order as retired, on its own day. One the program
  cannot read is counted in "Inputs not read".
  A mark saying the engine failed on an input is different: the reporter
  then sends no daily summary for that log, and pages you urgently that the
  journal cannot be read. The dashboard still shows the day's orders, but
  calls none of them retired from then on. On a day the log records a
  retirement, its Orders card also says "Retirements not read", with the
  reason, and that an order retired that day may show as released or not be
  listed (one released on an earlier day gets no line): check IBKR for those
  orders. A failure on a fill or a cancellation alone, on a day with no
  retirement, gives the reporter's page and the dashboard's general warning
  that the orders in the journal cannot be read, without that line; the
  dashboard still shows any sale alert that applies.
  In a log the reporter does read, the summary prints "Retirements not read"
  under its orders when it cannot check a mark and the day has a retirement
  it can read.
- "Open for information", near the end, names each alert for information that
  is still open when the summary is sent, and since when ("Action needed or
  for information", above). It is left out when there is none.
- Orders and fills are listed on the day (UTC) the log records them, and a
  past day's figures never change. So an order released on one day and
  retired on a later one still says "released (send requested)" for the first
  day, and is listed as retired under the later day's orders. The summary is
  sent once for a day on which a market session closed, soon after that close.
  So a retirement recorded after that day's summary went out, or on a UTC date
  with no session close (a weekend, a holiday, or Friday evening in New York
  once it is past midnight UTC), is in no summary sent to you. The dashboard
  shows it while that is the latest day in the log, the routine
  "order ... retired" message tells you when it happens, and
  `journal-query orders` always lists it, with who retired it, when and the
  detail.
- Equity against SPY pairs only an accepted account snapshot whose timestamp
  matches SPY's close exactly and stood as of that close. A withheld rebalance
  (including all-unaffordable, rebalance-in-progress or no-eligible-names)
  keeps its point when that snapshot stood; stale-account-snapshot excludes
  it. A reading stamped at read time is never used as a close. An unreadable
  past decision or account snapshot omits the session and says "account point
  unknown for <date>". An account snapshot stamped at the benchmark's close
  whose paired broker snapshot is unreadable gives the same warning, whatever
  another run read at that close, so the point reads the same before and
  after a restart. A second batch in the same run at a close that already
  stood, whose broker snapshot is unreadable, likewise makes that close's
  point unknown, before and after a restart. One stamped at read time is
  never a close, so its session is left out without that warning.
  This also applies to earlier runs. Across runs an account snapshot counts
  only if it is later than the last reading an earlier run stood on, so when
  two runs both read a close the earlier run's reading stands, for the point
  and the costs' average net liquidation alike, both while the later run is
  the current one and once it is an earlier one. A failed reading is no
  reading stood on: when an earlier run's last reading failed and was stamped
  at read time, say the next morning, a later run's valid reading of the
  close before it still gives that close's point and counts in the average.
  An earlier run's reading whose paired broker snapshot is unreadable
  likewise holds no close across runs, so a later run's valid reading of that
  close counts in the costs' average although that close's point stays
  unknown.
  When paired closes bracket a session with no account point, every deposit
  or withdrawal inside that gap is counted at the **end of the gap for the
  account's time-weighted return**, because there is no account point inside
  the gap. The SPY shadow mirrors each transfer on its **own session date**,
  in session order, priced at that session's SPY index. The dollar gap
  therefore includes SPY's growth on a gap deposit from its real date to the
  paired close. SPY's return is the growth index, with no transfer term, and
  is unaffected by this account convention. Account returns within the gap
  cannot be resolved without intermediate valuations.
  The comparison needs two paired points before it shows a comparison. The summary then opens with the same verdict line as the card,
  with the dollar gap and both accounts' values beside it ("Beating SPY by
  1.3 points since 2027-03-01; dollar gap +130.00 (account 13130.00, SPY
  shadow 13000.00)"). The returns are time-weighted, against the SPY shadow
  account ("How the comparison with SPY works", above), and the sentence of
  what is counted follows them. The comparison names the dates it runs
  between; the last date can be earlier than the summary's day when that day
  has no paired snapshot and close.
- The day's change compares the summary's day with the paired point before
  it, with that day's transfers taken out, and names both dates, so a gap of
  missing days shows as a longer span.
  When the summary's day has no paired point it says "Day: not available"
  rather than showing an earlier day's change as today's.
- Fills are read in both forms the engines record: the Turtle engine's and
  the Boost and momentum engines' (which name the side and the client order
  ID). Neither is counted in "Inputs not read".
- The line "Costs this month: commissions X, fees Y, interest Z" gives the
  month's commissions, fees and interest paid less interest received (the
  dashboard's costs card, above, has the year, the start and the share of
  net liquidation). When the Flex reader's costs are not available yet it says
  so in brackets, and the commissions on fills are still counted.
- Every sale back to 98% withheld that day is listed under "Sales back to 98%
  withheld", with its reason, what fired it and the engine's detail. A lapse
  (`lapsed`: what fired the sale ended before a good snapshot came) appears
  only here, never as an alert.
- Every trade the program sized but did not order that day (ADR 0026, point
  8) is listed under "Trades skipped", with its client order ID, side,
  instrument, the shares the rule asked for (to at most six decimals; a smaller size is shown in scientific notation) and its reason
  (`below-one-share`, `scaled-below-one-share` or `held-by-working-sells`;
  [momentum minimum lot](momentum-minimum-lot.md)). A fractional trade
  (`below-increment`, `scaled-below-increment`) shows the money it was worth
  and the recorded increment instead of shares, such as `value 12.50
  (increment 1 share)`; money in whole cents shows two decimals, any other
  amount keeps every recorded digit (`value 12.345`). For
  `scaled-below-increment` it is the amount before the budget scaled it
  (`value 1500.00 before scaling to the budget (increment 1 share)`), and a
  `held-by-working-sells` skip in the Traditional IRA reads the same way. The dashboard shows the
  same list.
- When the reporter set a channel aside, the summary it sends on the others
  ends with "Channels not delivering:" and each such channel and why.
- With the IBKR adapter, the summary shows the cash checks of **that
  session's own** reading after the close, though it is usually taken the
  next morning (ADR 0019, amended 2026-10-18): "Cash drift since
  the previous close", the day's difference the adapter accepted (at most 1%
  of net liquidation), and "unexplained cash since the cash was last
  explained", that difference added up since a reconciliation the engine
  explained, or since the latest starting book you approved (for Boost
  always that starting book, since its book carries no cash; approving a
  fresh run with a new starting book starts the figure again from it). A figure that keeps growing is a posting no trade
  explains: check the account in IBKR.
- When that reading could not stand for the close, the summary says "Cash
  drift: not checked" and the reason, from the first failure on. The net
  liquidation, cash and holdings it shows are then that failed reading's, at
  the read time stated beside the net liquidation; they enter no return and
  no average net liquidation, of that day or a later one.
- When no reading in the log counts for that session, the summary says "Cash
  drift: not checked (the log holds no reading that counts for this session
  yet ...)", and never repeats an earlier session's check. Go by the time
  stated with the net liquidation for how old its account figures are. The
  cases: the session was caught up on in one batch with a later one, and the
  batch is read once, for its last session ([market data](market-data.md));
  the adapter sent only its reconciliation, since it could not check the
  reading against any book; the engine refused the reading, as no later than
  the last one; or the record does not read ("Inputs not read" then counts
  it, when it is dated by that day).
- If a batch ever held no mark, the log would not show which of its sessions
  a failed reading was taken for. The summary then says so, "the log does not
  show which session it was taken for", with the reason, and does not guess.
  The adapter marks every instrument with a bar, held or not, so an account
  holding nothing is not such a case.
- `/api/summary.json` gives the same check (`CashChecked`, `CashUnchecked`,
  `CashUncheckedReason`, `CashNotRead`, `CashDrift`, `UnexplainedCash`) for
  the latest closed session, named in `CashSession`.
- A reading is tied to its session by the log's order, not by its date, so one
  taken after a weekend or a holiday, or the same evening, is still the
  closed session's. A snapshot taken while the market is open is no
  session's check.

## Which chapter explains each alert

Find the alert's title here, then read that chapter's "What can go wrong"
table for what the program did and what you do. `<account>` is the account's
name; the other words in angle brackets are filled in by the reporter.

The Gateway reminder intervals below run from each channel's **saved**
delivery time. If the reporter cannot save a delivery or a clock correction,
a page can repeat at every eligible check (see [Paging invariant](#paging-invariant)).

| Alert title | Urgency | Explained in |
| --- | --- | --- |
| `<account>: order refused (<reason>)` | Class: capital-safety. urgent | this chapter, below; the reason, in the next table |
| `<account>: decision withheld (<reason>)` | Class: capital-safety. urgent or routine, by reason | this chapter, below; the reason, in the table after next |
| `<account>: no engine heartbeat` | Class: capital-safety. urgent | this chapter, below |
| `<account>: the reporter cannot read the journal` | Class: capital-safety. urgent | this chapter, below |
| `<account>: the orders in the journal cannot be read` (on the dashboard only; never sent) | Class: capital-safety. urgent | this chapter, below |
| `<account>: the run's settings file is missing` | Class: capital-safety. urgent | this chapter, below |
| `<account>: the reporter cannot check the heartbeat` | Class: capital-safety. urgent | this chapter, below |
| `<account>: account changed` | Class: operational. routine; never paged | this chapter, below |
| `<account>: Flex token expiry date <problem>` | Class: operational. routine once per problem, never paged | [Flex token expiry](reconciliation.md#flex-token-expiry) |
| `<account>: Flex token <expires or expired> on <date>` | Class: operational. routine weekly from 30 days out, urgent from 7 days out and after expiry. The weekly issue closes on escalation. Renewal is still due. | [Flex token expiry](reconciliation.md#flex-token-expiry) |
| `<account>: no Flex reading began on the last trading morning (ti-flex@<account>.service)` | Class: capital-safety. urgent, once per episode | [reconciliation](reconciliation.md), "When no reading ran" |
| `<account>: the history of earlier runs is unavailable` | Class: operational. routine | this chapter, below |
| `<account>: a restored log looks newer than the current run` | Class: operational. routine | this chapter, below |
| `<account>: a log in the engine's folder repeats a key` | Class: capital-safety. urgent | this chapter, below |
| `<account>: engine <state> (<reason>)` (Degraded or Halted). A reconciliation's own state is announced by its reconciliation alert instead, so this one is mostly the risk gate's, `risk-limit-breached`. A Degraded alert's text names its scope (instruments, orders, cash; for a reconciliation's reason, "What differed"; for `risk-limit-breached`, that the gate refused an order that broke a hard limit, named in the order-refused alert), the account, what is withheld and what still goes, and the runbook section to follow: `docs/runbooks/halted-account.md`, "First, in every case", for `risk-limit-breached`, and `docs/runbooks/reconciliation.md`, "First, in every case", for a reconciliation's reason. A Halted alert points the same way. On cash alone: every buy is withheld and every sell still goes. On an instrument: every buy and every order on the named instrument are withheld; sells of other instruments still go. On an order: its instrument, shown in brackets after it, is frozen and sells of others still go; when the record gives an order no instrument, or says the orders are unknown ("orders no record states"), every instrument is frozen and no other sell goes. Only the joint account's text adds the exception, the one sale back toward 98% of the instrument Boost holds when Boost's exit fires or the margin alarm is urgent; an IRA's names no sale back to 98%, Degraded or Halted, since that sale does not apply to the IRAs | Class: capital-safety. urgent, repeated until acknowledged | [states and kill switch](states-and-kill-switch.md); a reconciliation's own reasons in [reconciliation](reconciliation.md) |
| `<account>: state at reporter start: <state>`, and any alert whose title begins "state at reporter start:" | Class: capital-safety. urgent, once per channel | this chapter, "The reporter itself" |
| `<account>: state at reporter start (approval from this history is blocked): <state>` | Class: capital-safety. urgent, once per channel | this chapter, "The reporter itself" |
| `<account>: the daily summary has no channel: name your own ntfy server` | routine, once | this chapter, "The reporter itself" |
| `<account>: order <id> rejected, two orders in a row; Boost buys stopped` and `<account>: order <id> rejected: another rejection while Boost's buys are stopped (<nth> since the stop)` | Class: capital-safety. urgent | [Boost](boost.md), "What can go wrong" |
| `<account>: margin cushion <level>` | Class: capital-safety. urgent at the urgent level, otherwise routine | [states and kill switch](states-and-kill-switch.md), and the [margin warning](../runbooks/margin-warning.md) runbook |
| `<account>: broker snapshot could not read <values>` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: broker snapshot record could not be read` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: approval from this history is blocked, check IBKR by orderRef first` | Class: capital-safety. urgent, repeating until acknowledged | [states and kill switch](states-and-kill-switch.md) |
| `<account>: reading after the close could not stand for the close` | Class: capital-safety. urgent | [market data](market-data.md), "When a failed reading pages you" |
| `<account>: sale back to 98% released for sending (<instrument>)` and `... released, not sent (<mode>)` | routine | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale back to 98% filled <filled> of <wanted> (<instrument>)` | routine | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale back to 98% failed (<status>, <instrument>)` | urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale back to 98% complete after IBKR reported <status> (<instrument>)` | urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale of <instrument> withheld (<reason>)` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale of <instrument> withheld, sell by hand (<reason>)` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale of <instrument> withheld, check IBKR before any sale (<reason>)` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale back to 98% refused, sell by hand (<instrument>)` | urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale back to 98% refused, check IBKR by orderRef first (<instrument>)` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: sale of <instrument> withheld, check IBKR by orderRef first (<reason>)` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: the reporter cannot deliver to <channel>` | Class: capital-safety. urgent | this chapter, "What can go wrong" |
| `<account>: the reporter's -channel names <channel> more than once` | Class: capital-safety. urgent | this chapter, "What can go wrong" |
| `<account>: no recorded mark for <instrument>` | Class: capital-safety. urgent | [states and kill switch](states-and-kill-switch.md) |
| `<account>: reconciliation <classification> (<id>)` | Class: capital-safety. urgent, repeated until acknowledged | [reconciliation](reconciliation.md) |
| `<account>: rebalance withheld (<reason>)` | Class: capital-safety. urgent, repeated until acknowledged | this chapter, "What pages for an IRA" |
| `<account>: <instrument> withheld this month (missing mark: <transient or final> — <detail>)` | Class: capital-safety. urgent, repeated until acknowledged | this chapter, "What pages for an IRA" |
| `<instance>: sell of <instrument> incomplete after the session ending <day> (<n> shares outstanding)` | Class: capital-safety. urgent | this chapter, "What pages for an IRA" |
| `<instance>: sell of <instrument> released for sending, state unverified (latest session read ending <day>)` (on the dashboard only; never sent) | Class: capital-safety. urgent | this chapter, "What pages for an IRA" |
| `<instance>: sell of <instrument> ended <how>, <n> shares still held` | Class: capital-safety. urgent | this chapter, "What pages for an IRA" |
| `<instance>: sell of <instrument> ended <how>, <n> shares unsold at its end; a later rebalance has since been decided` | Class: capital-safety. urgent | this chapter, "What pages for an IRA" |
| `<instance>: sell of <instrument> ended <how>, <n> shares unsold at its end; a later decision's session cannot be told` | Class: capital-safety. urgent | this chapter, "What pages for an IRA" |
| `<instance>: sell of <instrument> held back, <n> of its <m> shares counted as already being sold` | Class: capital-safety. urgent, repeated until acknowledged | this chapter, "What pages for an IRA" |
| `<account>: reconciliation pending-cash-read (<id>)`. Its text begins "<account>: cash differs from the book by <amount> (<direction>) on <day>; the Flex reader has not covered that day yet; the account stays <state>; <buys>; it becomes Degraded if unexplained after the Flex reader covers <day> or more than 2 sessions close since, whichever comes first.", where `<state>` is the state already in force, and the sentence reads "the account is <state>" instead of "stays" when the same reconciliation input also moved the state (it settled an earlier pending difference as Degraded on cash), `<direction>` is "an increase, like a deposit" or "a decrease, like a withdrawal", and `<buys>` is "buys continue, sized without the increase until the reader explains it", "buys are withheld while an earlier cash decrease is undecided, and sells and exits continue" (an increase found while an earlier decrease waits) or "buys are withheld until the reader explains it, and sells and exits continue". Whichever way the cash moved, `<buys>` instead says what the gate refuses when the account is not Normal or the kill switch is not off, checked in the gate's order: Halted, "while it is Halted every order is refused: buys, sells and exits"; the kill switch engaged, "the kill switch is engaged, so every order is refused: buys, sells and exits"; its latest record unreadable, "the kill switch's latest record cannot be read, so it may be engaged, and if it is, every order is refused: buys, sells and exits"; in the joint account each of these reads "every order is refused but the one sale back to 98%: buys and every other sell". Degraded on cash alone, "while it is Degraded every buy is refused, and every sell continues, sized from IBKR's latest holding"; Degraded on an instrument or an order, "while it is Degraded every buy is refused;" then what its scope freezes and whether other sells continue, as in the reconciliation alert above (a scope that names nothing, which should not occur, reads "every instrument is to be treated as frozen, since its scope names none" and "no other sell goes"), and, when the incident's orders are unknown and the kill switch is not engaged, that alert's sentence on stopping them with the kill switch after the text. With the kill switch's latest record unreadable on a Degraded account, or on a Normal one where buys are withheld, `<buys>` gives first what is refused for certain (the Degraded text, or "buys are withheld until the reader explains it" or "buys are withheld while an earlier cash decrease is undecided"), then "; " and the unreadable kill-switch text; with the kill switch engaged on a Normal account where buys are withheld, `<buys>` likewise gives the withheld text first, then "; " and the engaged text. The closing clause follows the state: "it becomes Degraded if unexplained after ..." on a Normal account, "its Degraded scope takes in cash if unexplained after ..." on a Degraded one whose scope does not yet hold cash, "it remains Degraded on cash if unexplained after ..." on one whose scope already does, and "it stays Halted if unexplained after ..." on a Halted one, since Halted overrides Degraded. Outside Normal, or with the kill switch not off, the private text's copy of the gate's detail leaves out the gate's words on buys after "like a deposit" or "like a withdrawal", keeping its figures; a detail whose words on buys are not the gate's own is cut to its first clause, the figures of the difference, when it begins "pending-cash-read: " and has a "; " after them, and is otherwise replaced by "pending-cash-read (detail in the journal)". On a Halted account that copy also leaves out the gate's closing words "or it is Degraded on cash once ...", since Halted overrides Degraded. The account's state does not change; the public relay's copy leaves the amount out; a later reading of the same difference sends nothing, its settling sends nothing, and only its turning Degraded sends the reconciliation alert above | urgent. An increase with the account Normal, the kill switch off and no earlier decrease undecided is for information: sent once, then in the daily summary until it clears ("Action needed or for information"). Otherwise repeated until acknowledged | [reconciliation](reconciliation.md), "A deposit or withdrawal you make" |
| `<account>: venue report <id> not read` | Class: capital-safety. urgent | [order lifecycle](order-lifecycle.md) |
| `<account>: operator clearance <id> not read`. Its text names the clearance's order IDs when its record can be read that far | Class: capital-safety. urgent | [order lifecycle](order-lifecycle.md) |
| `<account>: operator clearance <id> refused`. Its text names the clearance's order IDs | Class: capital-safety. urgent | [order lifecycle](order-lifecycle.md) |
| `<account>: order <id> not acknowledged` | Class: capital-safety. urgent | [order lifecycle](order-lifecycle.md) |
| `<account>: order <id> acknowledged` | Class: capital-safety. routine | [order lifecycle](order-lifecycle.md) |
| `<account>: order <id> retired (<reason>)` | Class: capital-safety. routine | [order lifecycle](order-lifecycle.md) |
| `<host>: the server's clock failed its check` (the server's name, not an account's) | Class: capital-safety. urgent | this chapter, below, and [server](server.md), "The clock" |
| `<host>: IB Gateway session used by another login` (with the instance name for a separate Gateway) | Class: capital-safety. Urgent one-shot, once per new dialog, sent to every channel at once, at any hour, and resolved immediately after delivery. It cannot wait for session-near because it resolves at once. Another login used the Gateway's username. IBC documents keeping or recovering the session against another TWS or Gateway session; the same is expected for the IBKR app and website, but is not yet confirmed by a real event. Stop using that username elsewhere. If the Gateway's logged-out page follows, the setting did not hold, and that page's remedy applies. | [server](server.md#when-another-login-takes-the-gateways-session) |
| `<host>: IB Gateway is logged out` (the server's name) | Class: operational. urgent, reminded under the paging policy (no more than hourly; per escalation period if longer) while eligible | [server](server.md), "The Gateway is logged out" |
| `<host>: IB Gateway is logged in but IBKR's servers are unreachable` | Class: operational; same Gateway incident, reminded under the paging policy (no more than hourly; per escalation period if longer) while eligible. Names the accounts whose adapters show unresolved loss | Do not restart the Gateway or start the adapters yourself. Read the healer journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`); inside a window wait for the healer; otherwise stop and tell the developer (give them the healer's row). The Traditional IRA's healer journal is `journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. A stand-down row (`order-busy`, `guard-unreadable`, `login-problem`, `owner-stopped`) is diagnosis only. |
| `<host>: IB Gateway: IBKR's servers treated as unreachable (login status unknown)` | Class: operational; same Gateway incident, opened by the restart count alone, or with IBC's newest login event a start line or a restarted Gateway's login screen, reminded under the paging policy (no more than hourly; per escalation period if longer) while eligible. Two quiet firings end the start loop but do not close it | Do not restart the Gateway or start its adapters yourself. Read the healer journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`) for diagnosis only, then stop and tell the developer (give them the healer's row, if any). The Traditional IRA's healer journal is `journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. |
| `<host>: IB Gateway reset wait` | Class: operational. urgent; same Gateway incident | [server](server.md), "What can go wrong, and what happens then" |
| `<host>: <unit> failed` (the server's name and the failed unit's, such as `ti-adapter-boost.service`) | Class: operational; capital-safety for an engine, adapter or Gateway failure near a session. urgent | this chapter, below, and [server](server.md), "A failed unit"; the engine's and adapter's chapters have a row for their own unit |
| `<host>: <unit> failed and recovered` | Class: operational; capital-safety for an engine, adapter or Gateway failure near a session. routine, once per undelivered episode | this chapter, "The reporter itself" and "Paging invariant" |
| `<host>: <unit> still failing` | Class: operational; capital-safety for an engine, adapter or Gateway failure near a session. urgent, at most hourly | this chapter, "The reporter itself" |
| `<account>: waiting for a complete IBKR reading since <time>`, `<account>: delivery <name> waits for a complete IBKR reading` (or `<n> deliveries wait`) and `<account>: the reporter cannot read the adapter's incomplete-read record` | Class: capital-safety for the first two, operational for the third. urgent, once per episode (the waiting deliveries in one page, again only when another starts waiting) | [IBKR adapter](ibkr-adapter.md), "What can go wrong" |
| `<account>: daily summary <date>` | routine | this chapter, "What the summary shows, and its limits" |

**Why an order was refused.** The reason in `order refused (<reason>)`:

| Reason | Explained in |
| --- | --- |
| `kill-switch`, `engine-degraded`, `engine-halted`, `sale-attempted`, `broker-holding`, `sell-exceeds-holding`, `stale-broker-snapshot`, `undecided-order`, `order-count`, `order-size`, `price-band`, `missing-mark`, `unvalued-holding`, `pending-cash-decrease` | [states and kill switch](states-and-kill-switch.md) |
| `margin-exposure` | [Boost](boost.md) |
| `ira-exposure`, `insufficient-cash` | [momentum](momentum.md) |

**Why a decision was withheld.** The reason in `decision withheld (<reason>)`,
and whether the alert is urgent:

| Reason | Urgency | Explained in |
| --- | --- | --- |
| `missing-bars`, `stale-account-snapshot` | urgent (missing data) | [engine](engine.md) |
| `missing-universe`, `histories-missing` | urgent (missing data) | [momentum universe](momentum-universe.md) |
| `labels-missing` | urgent | [momentum universe](momentum-universe.md) |
| `all-unaffordable` (retired D7-L only: seen in a recorded log, never from a run this build starts) | urgent | [momentum minimum lot](momentum-minimum-lot.md) |
| `no-eligible-names`, `insufficient-trend-history` | routine | [momentum](momentum.md) |
| `rebalance-in-progress` | routine | [momentum](momentum.md) |

**Reasons that come in other titles, or in no alert:**

- A sale back to 98% withheld: `stale-broker-snapshot` (in `sale of
  <instrument> withheld (<reason>)`), `broker-values-unreadable` and
  `non-positive-broker-values` (in `sale of <instrument> withheld, sell by
  hand (<reason>)`), `unknown-working-sell` (in `sale of <instrument>
  withheld, check IBKR before any sale (<reason>)`), or, for any of
  these three, `sale of <instrument> withheld, check IBKR by orderRef first
  (<reason>)` when approval from this history is blocked; `nothing-to-sell` and
  `lapsed` send no alert (a lapse is in the daily summary). All in
  [states and kill switch](states-and-kill-switch.md).
- An engine state's reason: `risk-limit-breached` in
  [states and kill switch](states-and-kill-switch.md);
  `reconciliation-unexplained` and `reconciliation-unverifiable` in
  [reconciliation](reconciliation.md).
- A skipped trade: `below-one-share` and `scaled-below-one-share` (in the
  Traditional IRA's fractional shares `below-increment` and
  `scaled-below-increment`) send no alert; `held-by-working-sells` in an IRA sends `sell of <instrument> held
  back` ("What pages for an IRA", below). All are listed under "Trades
  skipped" in the summary and the dashboard; see
  [momentum minimum lot](momentum-minimum-lot.md).

## What can go wrong, and what the program does then

`journalctl -u ti-reporter@<instance>` shows every reporter run's error;
`journalctl -u ti-dashboard` the dashboard's. On the server `<instance>` is
`boost`, `trad-ira` or `roth-ira`.

### Alerts this chapter explains

| What you see | What the program does | What you do |
| --- | --- | --- |
| `<account>: order refused (<reason>)` | Class: capital-safety. The risk gate refused one order before anything was sent to IBKR. The reporter sends this urgent alert once per refused order (once per kill-switch engagement, once per stale-snapshot episode, and once per pending cash difference for `pending-cash-decrease`). It is not repeated. The body names the order, its side, size, limit price and the gate's detail | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise look the reason up in "Which chapter explains each alert" in the alerts chapter; that chapter's table says what to do |
| `<account>: decision withheld (<reason>)` | Class: capital-safety. (For a Boost session; a momentum month-end withheld decision is paged as `rebalance withheld`, "What pages for an IRA", below.) The engine decided no new targets for that session. Positions and orders already in place are unchanged. One alert per run of the same reason; a decided session ends the run, and the reason coming back later is a new alert. Urgent when an input is missing, no stock is affordable or sector labels are missing; routine otherwise | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise look the reason up in "Why a decision was withheld" in the alerts chapter; that chapter says what to do |
| `<account>: no engine heartbeat` | Class: capital-safety. The log has not changed while `-heartbeat-sessions` NYSE sessions (default 2) closed. One urgent alert per silence; a later silence is another. Orders already at IBKR are unaffected | `systemctl status ti-engine@<instance>` and `journalctl -u ti-engine@<instance>`. If it crashed, resume it; otherwise start a fresh run you approve ([restart](restart.md); runbook `docs/runbooks/durable-log.md`, "Restarting an engine") |
| `<account>: account changed` | Class: operational. The new run's approval names an intact log whose configuration belongs to another account. The equity comparison starts with the first run on the current account; the daily summary states that starting point. One routine note per account boundary, saved across reporter firings, never sent to Pushover | Nothing, if the account changed as intended. The earlier log is intact and needs no restore |
| `<account>: the history of earlier runs is unavailable` | Class: operational. The chain of runs behind the current log is broken: the body names the two logs and why. Only the equity comparison is affected: every other alert and the daily summary are sent as before, and the summary's equity section reads "history unavailable: the chain of runs is broken between <log A> and <log B>", then gives the comparison over the intact runs, as the dashboard does. Once per account, break and kind of break: the same link broken for another reason (a restored log that is not the one approved, or an earlier log that once could not be read and is now found to repeat a key) is another alert. A break whose reason becomes a repeated key, or a reconciliation result recorded as an input, is therefore a new alert, and its full text gives only the advice to leave that log exactly as it is and stop for a person, with no restore advice, and says that if an earlier alert for this link gave restore advice, that advice no longer applies: do not restore over this log. Every such alert withdraws an earlier alert of another kind for the same link: its issue is closed after this alert is sent (a close that fails is retried), and a return to the earlier kind is told again. Once a firing finds the chain whole, the account's breaks are forgotten, so a later break alerts again | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise if the reason says the earlier log repeats a key, leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (`docs/runbooks/durable-log.md`, "A log that repeats a key"); if the full text names no earlier log, keep the log it names unchanged and stop for a person, unless the full text says otherwise; otherwise restore the earlier log as the full text says, before any restart. The full text says otherwise only when it names no earlier log and the reason says its run refused its approval and accepted none: then follow [restart](restart.md)'s row for that refusal. A reason that says the earlier log records a reconciliation result as an input is never restored over: leave that log exactly as it is and stop for a person, since the engine wrote it that way and no backup mends it; the phone's line for that case gives only this stop (alerts and dashboard, "The history across restarts"). Restore the earlier log the full text names from a backup as the engine wrote it, keeping its modification time and owned by `ti-trader`, before any restart, and check that it is older than the current log (alerts and dashboard, "The history across restarts"). The full text gives the commands: `sudo rsync -a --chown=ti-trader:ti-trader`, or `sudo cp -p` then `sudo chown ti-trader:ti-trader`, and `ls -l --time-style=full-iso`. If it cannot be recovered, the history starts at the first intact run from then on. Never put back a log moved into `quarantine/` |
| `<account>: a restored log looks newer than the current run` | Class: operational. A log the chain of runs names as an earlier run has a newer modification time than the current run, usually a log restored from a backup with the time of the restore. The body reads "<restored log> looks newer than the current run <log>; fix its modification time before the next restart". The running engine is unaffected, but the engine finds the latest run by modification time, so its next start would take the restored log for the latest run. Once per account and pair of logs | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise before any restart, restore the log again from its backup with `sudo rsync -a --chown=ti-trader:ti-trader` (or `sudo cp -p` then `sudo chown ti-trader:ti-trader`), or set its time back with `sudo touch -d '<a time before the current log's>' <restored log>`, and check with `ls -l --time-style=full-iso` that it is older than the current log (alerts and dashboard, "The history across restarts"). If the engine already refused a start saying the latest earlier run is the restored log, do not approve that log: fix its time and start again with the approval naming the current log |
| `<account>: a log in the engine's folder repeats a key` | Class: capital-safety. While looking through the journal's folder for the current run, the reporter found another log there that states a key twice in one object, or a key outside ASCII. The reporter reads only part of each other log: its first two groups of records, or the whole log when two logs start alike and it must tell which is newer. A repeat further into a log raises no alert here; the engine's next start, which reads every log whole, still refuses it for a person. The body gives the reader's refusal, naming the line and where in it, never a value. The journal itself was read and its alerts still go, but the engine's next start reads every log in the folder and will refuse to start on this one. Once per account and refusal | Stop for a person. Keep the log unchanged: do not quarantine, edit, delete, resume or restore over it (`docs/runbooks/durable-log.md`, "A log that repeats a key") |
| `<account>: the reporter cannot read the journal` | Class: capital-safety. The log does not verify, mixes runs, is missing, holds a decision record that fails its checks, or records a reconciliation result as an input. No other alert from that log is sent and no summary; the heartbeat is still checked unless the body says "The heartbeat is NOT checked" and why. Once per account and problem; the run exits with the error | Check the file with `sudo -u ti-trader journal-query` ([journal-query](journal-query.md)); never edit it. Runbook `docs/runbooks/durable-log.md`, "A log that cannot be read". Until it reads, nothing in it reaches you: watch the account in IBKR's app |
| `<account>: the orders in the journal cannot be read`, on the dashboard only | Class: capital-safety. The dashboard cannot list unread IBKR reports or unacknowledged orders. It keeps verified sale alerts, but fills and cancellations may be missing. The urgent warning names each automatic sale back to 98% released for sending whose outcome is still unknown. The reporter refuses the same log and pages "the reporter cannot read the journal". For a mark the reader cannot place, Momentum sells get no "ended" card and no counts: each sell released for sending shows, from its release on, as "released for sending, state unverified" until the account runs from a log whose marks are all placed | Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise check all open orders and executions at IBKR, and each order reference the warning names. Before any hand sale follow [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely) from the start. Follow the row above for the log itself and never edit it |
| `<account>: the reporter cannot check the heartbeat` | Class: capital-safety. The NYSE calendar does not cover the span (it covers 2022 to 2030), so a silent engine would go unreported. Once per problem; the run exits with the error | Install a build whose calendar covers the year. Until then check the engine yourself each trading day |
| `<host>: the server's clock failed its check` | Class: capital-safety. The reporter runs the clock check (`/usr/local/libexec/trend-investing/clock-check.sh`) at every firing, after it has sent the firing's other alerts, so a slow check never holds them back. A clock behind IBKR's makes every engine on the server count the account reading as stale and withhold every sell (ADR 0019). **When it pages:** normally after two failed checks in a row, one timer period apart, so within 10 minutes of the clock going wrong. If the reporter cannot use the saved failure count or cannot save the failed check, it pages at once and says the run of failures is not known; a count that already reached two is stated as it is. Once the page has reached one channel, the next firing sends it to any channel it missed (a failed send whose save also failed), without waiting for the count. If the reporter cannot take the record's lock, it still makes the check and sends any page due, marked "Reporter state not saved." with a line saying the lock could not be taken (another account's reporter may then send it too), and the firing fails. Without the lock it saves nothing to the record and closes nothing: the failure count is not saved, so a failed check pages at once, and a passing check leaves the close to the next firing that takes the lock. One passing check starts the count again. A check recorded more than 150 seconds ahead of the time now means the clock was set back, and that counts as a failed check in its own right (the alert then says the clock stepped back by about so long), so a clock that keeps stepping back pages on the second firing that finds it. **Once per server:** the clock is the server's, so every account's reporter shares one record of it, `/var/lib/trend-investing/reports/host-clock.json` (`-clock-state`), under a lock: one check per 5-minute period, one page per fault, whichever account's reporter made the check. The alert gives the time of the check, the skew it measured (this clock minus the reference), or says none was measured (the clock not synchronised, no reference reachable, the check missing, not executable or timed out), or that its output could not be read, and what the check said. A recorded delivery does not repeat during the same fault. The reporter saves a passing check and clears the phone delivery records together before closing the GitHub issue and cancelling the Pushover emergency (see “How an issue closes”). A channel that works forgets it at once. If `github-issues` is set aside at that moment (a missing token), its record is kept and the issue is closed by the first firing in which GitHub works again; ntfy is not held back by it. The same holds if the close fails (GitHub down, or its token refused): only that channel's record is kept, to retry the close, and a new fault still pages ntfy. A failed check while that close is pending keeps it pending: if the next check passes before a new page is due, the earlier issue is still closed. The earlier records are forgotten only just before the new fault's page goes, so they never suppress it; an issue tracker set aside at that moment keeps its open issue, which then stands for the new fault and closes at the next passing check. A working tracker keeps the earlier close only if the new page reaches it, so the page that comes due then says "An earlier GitHub issue for this alert may still be open, and its state is unknown": check that issue on GitHub but do not close it. The warning reaches ntfy, where the page's text begins with it, Pushover, where it comes at the end of what to do, and GitHub only when the page opens a new issue; an earlier issue still open is left unchanged, with no comment added. If the send to GitHub fails the firing fails, and GitHub is sent the page again at the next firing where the page is due: usually the next that finds the clock still failing, but if the failed check could not be saved and no save of that firing kept the page's deliveries, the count may start again and GitHub waits for the second failed check in a row. That resend, like a resend to any channel that missed the page, may or may not repeat the warning: it does when the record read at that firing still shows the earlier close pending (a save that failed before replacing the record leaves it; a save that failed only while flushing the folder has usually replaced it already, unless a power cut put the earlier record back), so act on the first page's warning and check GitHub. If the clock passes first, nothing more is sent to or closed on GitHub only when the reporter had saved that it forgot the earlier issue; if that save failed, or every send of the page failed, a later passing check may still close the earlier issue. A channel taken out of `-channel` has its record dropped by the next passing check, and the program no longer reaches what it opened: if `github-issues` was removed, close the open issue by hand. Reporters on one host naming different `-channel` lists share this record, so keep the lists the same | Run the check by hand and fix the time syncing, or on the Mac mini turn on the Mac's automatic date and time ([server](server.md), "The clock"). If the alert says the check **is missing**, run `sudo deploy/provision.sh clock`, which installs it. If it says the check **is not executable by this user**, the reporter's user (`ti-trader`) cannot run it: `sudo chmod 0755 /usr/local/libexec/trend-investing/clock-check.sh` (or run `provision.sh clock` again). If it says the check **timed out after 40s**, the check hung (a reference or `timedatectl` did not answer): run it by hand to see which, and check the network and `systemctl status systemd-timesyncd`. If it says the output **could not be read**, read what the check said in the alert; the check's wording and the reporter disagree, so install a matching build. Until the clock is right, expect sales to be withheld as `stale-broker-snapshot` |

The daily summary's line near its end, "Clock check: ok at <time> (...)" or "Clock check:
FAILED at <time> (...)", is the check the reporter ran in the same firing that
sent the summary, or, when another account's reporter was checking at that
moment, the last check recorded for the server; it appears only when the unit
passes `-clock-check`.

### What pages for an IRA

A missing mark withholds only that pick's buy for the month (ADR 0026,
amendment of 2026-10-29). The urgent page says
`<account>: <instrument> withheld this month (missing mark: <transient|final> …)`.
It includes the adapter's exact lookup reason: `transient` means the lookup
did not end within its timeout even after being asked twice in that reading
attempt; `final` means IBKR refused it or the name could not be resolved
unambiguously. Every later attempt to read the account that morning re-asks
unresolved names before a reading is delivered. If the log has no adapter
failure evidence, the page says `unknown`.

This is one incident per account, decision month and instrument, repeated
until acknowledged like a withheld-rebalance page. Its alert key begins
`pick-withheld:`. The matching order refusal produces no duplicate page.
The unbought allocation stays in cash; it is not redistributed. The missing
mark does not degrade the account, and every other limit still applies to
the other buys. Acknowledgement stops reminders, without changing the month's
decision. A decided month with no withheld picks emits no such page.


The Traditional IRA runs the same reporter and dashboard as Boost, as its own
instance (`ti-reporter@trad-ira`), and everything it says names the IRA's own
units: `ti-engine@trad-ira`, `ti-adapter@trad-ira`, `ti-gateway@trad-ira`,
`ti-flex@trad-ira` and `ti-data@trad-ira`. No page for an IRA ever names
Boost's units. The pages every account can send (a Halted or Degraded state, a
reconciliation, a refused or unacknowledged order, a lost heartbeat and the
rest of "Alert class index", above) come for an IRA too, except those of the
margin alarm, the sale back to 98%, Boost's stopped buys and an operator
clearance refused or not read. Beside them and
the withheld pick above, five things page you for an IRA, and one does not:

- A **unit failed.** Each of the five units above hands its failure to the same
  hook as Boost's, so unless [held](#maintenance-windows), `<host>: <unit> failed` is sent usually within a minute, at worst about 3.5 minutes with a slow journal and a held record lock ([server](server.md), "A failed unit") (to
  Pushover only when a session is near, with the default setting, as for
  Boost's).
  Every reporter instance lists every account's engine and adapter, both
  Gateways, the data jobs and the Flex readers, so a failure the hook could not deliver is paged
  by the next firing of whichever account's reporter runs. The data job and the
  Flex reader are run again by their timers, so their page is sent once and
  ends when a run ends well. For the engine, the adapter or the Gateway, an
  empty or unrecognised unit state from systemd counts as a failed check: that
  firing sends no unit-failure backup page, reminder or resolution, keeps every
  incident, fails and withholds the heartbeat; the next firing with usable
  answers decides. The state-at-start page is separate and can still name a
  failed unit whose answer was usable. For the data job or the Flex
  reader, such an answer is logged and retried at the next firing, keeps its
  incident and holds back nothing ("The reporter itself", below, the row
  `<host>: <unit> failed`).
- A **month-end rebalance was withheld**, for any reason. The IRA decides once
  a month, so a withheld decision skips a whole month, not a day, and it is
  paged as urgent and repeated until you acknowledge it (the same repeat rule
  as an engine state). The page names the reason.
- A **sell is still incomplete** on the first session after the rebalance
  released it. Sells go first; once every sell has filled or reached another
  accepted terminal event, buys are budgeted from the cash the configured cash
  rule allows ([momentum](momentum.md)); under `total-cash`, which the
  Traditional IRA uses, unsettled sale proceeds count too.
  A cancelled sell can leave unsold holdings when buys become eligible. The
  page comes on the first session it is still incomplete and again once at
  each later session while it stays so, naming
  the instrument and the shares outstanding.
- A **sell ended without filling in full**: IBKR cancelled or rejected it,
  it part-filled and then ended, or it was retired as never sent (its day
  ended before the adapter could send it). The unsold shares stay held. The
  page comes once for the order, at once, and says what the buy phase did:
  after a cancelled or part-filled sell the buys are planned once every sell
  has finished, on the cash available without that sale's proceeds (a
  Degraded or Halted engine refuses its buys). Orders go out only within
  their session's regular hours, and sending ends 5 minutes before the
  close (your decision of 2026-12-10), so when that last sell ended by
  IBKR's end-of-day cancel, or its report reached the engine within 5
  minutes of the close, the buys it releases are retired as session over,
  never sent: nothing is bought and the cash waits for the next month-end.
  The page says the buy phase went ahead only once IBKR reported on one of
  its buys; if it finds those buys retired it says so; with no buy outcome
  in the log yet it says the buys are planned now and are retired as
  session over if the report came within 5 minutes of the close or after
  it. A buy retired as session over reached the sender within 5 minutes of
  its session's close or after it, which is all the log shows of when it
  was released; the page says that, not that it was released after the
  close. If the engine counted a report and then failed, the page says instead
  that the engine stopped and plans no more buys ([the engine](engine.md), "A report counted before the engine failed"). After a
  retired sell the rebalance's buys never start, and that cash waits for
  the next month-end; and once your `operator rebalance-cleared` has ended
  the rebalance's remaining sells, its buy phase is never planned and that
  cash likewise waits for the next month-end ([momentum](momentum.md); ADR
  0026, point 5). If the
  sell was still working at a session first, its still-working pages stop
  when it ends and this page follows; it says it supersedes them. Your own
  `operator rebalance-cleared` ends orders without this page.
  The page and its dashboard card stay current only until the account's next
  month-end rebalance is decided: the page itself says the next month-end
  decides afresh from IBKR's holdings (ADR 0026, amendment of 2026-10-22:
  once the rebalance's orders are all terminal the next decision decides
  afresh), so once a later decision of the same account, for another
  rebalance, with the outcome `decided` is in the log, the ended sell is
  history. The dashboard lists it no more. The page is not lost: a reporter
  that had not yet delivered it (it was down, or the channel refused it and
  it waits to retry) still sends it once, worded as history: it says a later
  rebalance has since been decided and that the share count is as of the
  sell's end, and it leaves out the buy phase. A reporter that lost its state
  holds it back as history from before its fresh start. A withheld
  month-end decision decides nothing, so the card stays through it; so it
  does through your `operator rebalance-cleared`, since clearing a
  rebalance sells nothing and the shares may still be held, and through the
  sell's own decision recorded again, a decision of another account, or one
  the reporter cannot read.
  A buy-phase outcome that becomes definite only after the page went out
  (the buys retired as session over, so nothing was bought and the cash
  waits a month) gets **no notice of its own** (decided 2026-12-15, within
  ADR 0026's amendment of 2026-12-05, "a Momentum sell that ends unfilled
  pages once"): that amendment pages such a sell once, and each retired buy
  already gets the routine "retired (session over)" notice, once per order,
  which says it was never sent and why. The dashboard card is read afresh
  from the log each time, so it shows the definite outcome as soon as it is
  recorded. A second notice would repeat both.
- A **sell was held back** at the month-end: the decision wanted to sell or
  trim a holding whose shares are counted as already being sold, though no
  order of the run is known to be working. Either a sell placed by hand is
  open at IBKR, or you cleared a sell that IBKR never reported ended. The page
  names the holding and the shares counted. It repeats until you acknowledge
  it, and a later month that is held back again pages again. A sell placed by
  hand stops being counted once IBKR's snapshot no longer lists it. A cleared
  sell stays counted until a fresh run, even after IBKR shows it ended: the
  clearance does not release it ([momentum](momentum.md); ADR 0026, point 2.5).
  If the engine is Halted, or Degraded on that holding, clear that incident
  first ([states and kill switch](states-and-kill-switch.md)): the gate
  refuses the sell while it stands, and a fresh run whose approval does not
  clear it carries it in force, so the count is released but the sell still
  does not go. One fresh run can do both. Degraded on other instruments only,
  or on cash only, the engine refuses the month's buys but not this sell, and
  the fresh run alone releases it; until that incident is cleared, the sell
  goes only when IBKR's latest snapshot, its holdings and open orders both
  readable and the snapshot fresh, sizes it. The page is read from the run's
  own log, so once the reporter reads a fresh run's log it sends no more
  repeats, whether or not the approval cleared the incident. A Pushover page
  already ringing is not cancelled: it rings until you acknowledge it in the
  app or its 30 minutes pass. Its GitHub issue stays open unless the reporter
  saw your acknowledgement in the old run's log; close it yourself. If a later
  month-end holds the sell back again, a new page names the state that run is
  in.
- A **decided rebalance** whose sells complete pages nothing; the daily summary
  and the dashboard show it.

The dashboard shows one card per engine (Boost, the Traditional IRA and the
Roth IRA), each with its own engine's state. An existing engine folder with
no run or run.env shows as "no run yet: the engine has not started a run". A missing folder shows "journal unavailable";
the other cards are unaffected.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `<account>: rebalance withheld (<reason>)`, urgent, repeated until acknowledged. The reason is one of the withheld reasons in [momentum](momentum.md) (missing bars, a stale account snapshot, a missing universe, insufficient trend history, no eligible names, a rebalance in progress, all unaffordable, histories missing, labels missing) | Class: capital-safety. The month-end decision was withheld: nothing was ordered, held positions and orders are unchanged, and the account decides again only at the next month-end. One page per withheld month and reason; a decided rebalance sends none | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise read the reason in the title and the row of that reason in the chapter that explains it. Fix the cause (data job, universe, labels, a rebalance left in progress) and, if the month must not be skipped, start a fresh run as that row says. Once you have acted, acknowledge the page with the full key. If the phone shows `[redacted]`, [find the full key on the server](#account-numbers-on-the-phone). |
| `<account>: <instrument> withheld this month (missing mark: <transient or final> — <detail>)`, urgent, repeated until acknowledged, one per month and instrument. | Class: capital-safety. The month-end decision could not value this pick: the adapter found no mark for it (a lookup that timed out twice is transient; an IBKR refusal or an unresolvable name is final; the detail is the adapter's own words). The gate refused that buy only; the pick's weight stays in cash for the month, the other buys proceed and the account is not degraded (ADR 0026, amendment of 2026-10-29). | Run `operator acknowledge` with the full key, looking it up on the server if the phone shows `[redacted]` (alerts and dashboard, ["Account numbers on the phone"](#account-numbers-on-the-phone)). If the failure is final, check the name's spelling against IBKR before the next month-end; if transient, nothing: the next month-end asks again. |
| `<instance>: sell of <instrument> incomplete after the session ending <day> (<n> shares outstanding)`, urgent | Class: capital-safety. A sell the rebalance released has not filled in full or ended by the first session after its release. Sells finish first (by fill or another accepted terminal event); buys then fit the configured cash rule ([momentum](momentum.md)). Once per session while incomplete, using the current outstanding quantity; none once filled, cancelled, retired or cleared (a sell that ends cancelled, rejected or retired with shares unsold then pages once as `sell of <instrument> ended`, the row below). When the journal holds a refusal mark the reader cannot place, this card is not given; the sell shows as "state unverified", the row below | Stop the account's adapter (`sudo systemctl stop ti-adapter@<instance>`), then its engine (`sudo systemctl stop ti-engine@<instance>`). Use the deployment instance, such as `trad-ira`, from the reporter's `-account` flag or dashboard engine-directory name, never the journal's IBKR account number. In IBKR cancel the program's working order for the instrument and confirm no open order exists for the account from any client, including cancel-pending orders. Use the IRA checks in [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely), step 5. Check IBKR's executions and the actual position. Sell only what the rebalance still needs. Once the manual order has filled or been cancelled, record the hand sale with a fresh run approved with the post-sale book, then clear the carried unfinished rebalance with `operator rebalance-cleared` as `docs/runbooks/missed-rebalance.md`, "A restart mid-rebalance", says. A fresh run carries the unfinished rebalance and withholds every month until you clear it ([momentum](momentum.md)); it does not plan that rebalance again. |
| `<instance>: sell of <instrument> released for sending, state unverified (latest session read ending <day>)`, on the dashboard only | Class: capital-safety. The journal holds a refusal mark the reader cannot place, so its orders cannot be read: this card replaces the incomplete and ended cards of each sell released for sending (dry-run sells excepted), finished or not, from its release on, with no share count. `<day>` is the latest session close the log holds, which may be the close before the sell was released; it says nothing about the sell itself, and reads "(none read)" when the log holds no session close the reader can read. The reporter refuses this log and sends no sell page, only "the reporter cannot read the journal"; a fill, a cancellation or `operator rebalance-cleared` does not end the card (["What triggers an alert"](#what-triggers-an-alert), the paragraph on a mark the reader cannot place) | Stop the account's adapter (`sudo systemctl stop ti-adapter@<instance>`), then its engine (`sudo systemctl stop ti-engine@<instance>`). The sell may already have filled in full and there is no count to work from, so do not cancel, sell or clear from this card: check IBKR's open orders for the account from any client, including cancel-pending orders, the order's executions and the actual position, then follow the paragraph on a mark the reader cannot place in ["What triggers an alert"](#what-triggers-an-alert), and [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely) from the start |
| `<instance>: sell of <instrument> ended <how>, <n> shares still held`, urgent | Class: capital-safety. A sell the rebalance released ended without filling in full: `<how>` is `cancelled` or `rejected` (by IBKR, nothing filled), `part-filled` (some filled, then cancelled or rejected), or `retired` (never sent, as its day ended first or you retired it). Nothing more of it is sent. The page says what the buy phase did: once every sell has finished the buys are planned on the cash available, which lacks the unsold proceeds (a Degraded or Halted engine refuses its buys); it says they went ahead only once IBKR reported on one of them; when the last sell's report reached the engine within 5 minutes of the close or after it (IBKR's end-of-day cancel comes after it) the buys are retired as session over, never sent, and the page says nothing was bought and the cash waits for the next month-end, or, with no buy outcome in the log yet, that the buys are planned now and are retired so if the report came within 5 minutes of the close or after it; with a retired sell the rebalance's buys never start; and once your clearance has ended the rebalance's remaining sells, its buy phase is never planned. Once per order, sent at once; a still-working page for the same order stops when it ends. The dashboard shows the card, with the buy phase as the log now stands, until the account's next month-end rebalance is decided; then it is history and goes. Only a decided rebalance of a later decision session than the sell's own ends the card: the copy of the same rebalance's decision that its buy phase records when a buy has no mark (`<decision ID>:withheld-picks`) decides nothing afresh and does not end it, nor does a withheld decision. When the reporter cannot tell the sell's own decision session (its decision is missing from the log, cannot be read, or was recorded with two different sessions), no decision ends the card and it stays current. When it can tell the sell's own but not a later decision's (recorded with two different sessions), that decision does not end the card, but a following decided rebalance of a later decision session still does. Once such a later decided rebalance of the account is in the log, the card and the page are worded as the row after next says. A page not yet delivered by then is still sent once, in the wording of the row below; a reporter that lost its state does not send it again. None on the dashboard while the journal holds a refusal mark the reader cannot place: the sell then shows as "state unverified", the row above. None for a sell that filled in full, one your clearance ended, or a dry-run's own cancel. None either for a sell a fresh run carried from an earlier run: that run never released it, so the engine refuses IBKR's cancel of it and you get `venue report <id> not read` instead; the carried rebalance is dealt with by `docs/runbooks/missed-rebalance.md`, "A restart mid-rebalance", and step 5 of "A sell that ended without filling in full" | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise either leave the shares (the next month-end decides afresh from IBKR's holdings) or, if you sell them by hand now, first stop the adapter, then the engine (`sudo systemctl stop ti-adapter@<instance>`, then `sudo systemctl stop ti-engine@<instance>`), and only then sell as `docs/runbooks/missed-rebalance.md`, "A sell that ended without filling in full", says. To sell: stop the account's adapter, then its engine (the page gives the units, from the deployment instance, never the IBKR account number); confirm at IBKR no open order exists for the account; work out the quantity with the IRA rule in [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely), step 5, from IBKR's executions and the actual position, never from the number in the title; once that order has filled or been cancelled, start a fresh run approved with the post-sale book, and if the approval states a rebalance still in progress, record the clearance it prints with `operator rebalance-cleared` |
| `<instance>: sell of <instrument> ended <how>, <n> shares unsold at its end; a later rebalance has since been decided`, urgent | Class: capital-safety. The page of the row above, delivered for the first time only after the account's next month-end rebalance was decided (the reporter was down, or the channel refused it). The share count is as of the sell's end: the later rebalance was decided from IBKR's holdings and may already have sold the shares. It leaves out what the sell's own rebalance did about its buys. Same alert key as the row above, so still once per order and channel; the dashboard does not show it | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise check the account's actual position at IBKR first: a later rebalance has since been decided from IBKR's holdings and may already have sold the shares; if shares you do not want remain, first stop the adapter, then the engine (`sudo systemctl stop ti-adapter@<instance>`, then `sudo systemctl stop ti-engine@<instance>`), and only then sell as `docs/runbooks/missed-rebalance.md`, "A sell that ended without filling in full", says. Leaving any shares that remain is safe: each month-end decides afresh from IBKR's holdings |
| `<instance>: sell of <instrument> ended <how>, <n> shares unsold at its end; a later decision's session cannot be told`, urgent | Class: capital-safety. The card and page of the "still held" row two above, worded so once a decided rebalance of the account under another decision ID follows the sell's end but the reporter cannot compare its decision session with the sell's own: the sell's own decision is missing from the log, cannot be read or was recorded with two different sessions, or the later one was recorded with two different sessions. That later decision may be the account's next month-end rebalance, decided from IBKR's holdings, and may already have sold the shares, so the share count is as of the sell's end, not now. Like the history row above, it leaves out what the sell's own rebalance did about its buys and how much of the sale that rebalance still needs, since a later rebalance may have decided to keep or re-buy the instrument. The reporter does not take it as a later rebalance (fail closed), so the card stays on the dashboard. When the sell's own decision session cannot be told, no later decision ends it: it goes only when the account runs from a fresh run's log, since the dashboard and the reporter read the current run's log alone. When only the later decision's session cannot be told, a following decided rebalance of a later decision session than the sell's own ends it, and the card is then history, worded as the row above. Same alert key as the "still held" row, so still once per order and channel | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise check the account's actual position at IBKR first: a later decision may already have sold the shares; if shares you do not want remain, first stop the adapter, then the engine (`sudo systemctl stop ti-adapter@<instance>`, then `sudo systemctl stop ti-engine@<instance>`), and only then sell as `docs/runbooks/missed-rebalance.md`, "A sell that ended without filling in full", says. Sell only shares you do not want, counted from the actual position at IBKR, never from the number in the title. Leaving any shares that remain to a later rebalance is safe. Once you have checked the position, and sold by hand if you chose to, leaving the card is safe; do not start a fresh run only to clear it |
| `<instance>: sell of <instrument> held back, <n> of its <m> shares counted as already being sold`, urgent, repeated until acknowledged, one per month and instrument | Class: capital-safety. The month-end decided to sell or trim the holding, but those shares are counted as already being sold, so nothing more (or only the rest) was planned: no share is ever sold twice. This alone does not degrade the account; the month's other sells and its buys go ahead within the cash, so the account keeps one holding more than the strategy wants and never borrows. A Halted engine refuses every order, and one Degraded on this holding refuses its sells and every buy; the full text then says so, as of when it was sent, and puts clearing that incident first. The program does not try again before the next month-end. In fractional shares the count is rounded up to the order increment | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise if the engine is Halted, or Degraded on it, clear that incident first (`docs/runbooks/halted-account.md`), or a fresh run leaves the sell refused; then check IBKR for an open sell of it from any client: let one you placed yourself fill, or cancel it; if none is open and the sell ended, start a fresh run to release it, as `docs/runbooks/missed-rebalance.md`, "A sell held back", says. The full text has the steps for selling the shares now. Acknowledge the page with the full key. If the phone shows `[redacted]`, [find the full key on the server](#account-numbers-on-the-phone). Acknowledging stops repeats but leaves the count in place. |

### The reporter itself

| What you see | What the program does | What you do |
| --- | --- | --- |
| Nothing at all for a long time | Possible causes: the timer is not running, the binary is not installed, or every run stops before it sends (the rows below). If the whole server is down, the page comes from Healthchecks instead ([server](server.md), "The outside heartbeat"): your check `trend-investing-reporter` is down, and it names no account | `systemctl list-timers ti-reporter@boost.timer` shows the next firing; `systemctl status ti-reporter@boost` and `journalctl -u ti-reporter@boost` show the last run and its error |
| The journal says "reporter: waiting for the account's first run: .../run.env is missing or empty (start the engine once)", and the unit is not failed | No engine run has been started for the account, so there is no log to report on. The firing sends no alert of its own and, with nothing else wrong, succeeds and pings the outside heartbeat, so your Healthchecks check stays up: the reporter is alive, there is simply nothing to report yet ([server](server.md), "The reporter before the first run"). Nothing is paged | Nothing. Start the engine by `docs/runbooks/durable-log.md`, "Restarting an engine"; the next firing follows its log |
| `<account>: the run's settings file is missing`, urgent, and the unit failed | Class: capital-safety. `run.env` is missing or empty, but the account has run: the reporter's marker `<account>.ran` is in `/var/lib/trend-investing/reports`, or a `.log` file is in the engine's folder, or that folder cannot be listed. It does not know which log to read, so nothing in the log is sent and no summary; it does not check the heartbeat (the alert says why it is unchecked), sends no ping, and the firing fails | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise write `run.env` back as `docs/runbooks/durable-log.md`, "Restarting an engine", says; the next firing follows the log. Never delete the marker to silence this: it records that a run happened |
| The unit failed: the journal says the log named by `run.env` cannot be read or is missing | `run.env` exists, so a run was started and its log is expected: the reporter sends an alert for the unreadable journal on the channels it can and the firing fails, with no heartbeat ping. The unit's failure is paged once by the hook (`<host>: ti-reporter@boost.service failed`, below), not at every firing, with a reminder at most once an hour while every firing fails | Find the log `TI_RUN` names in `run.env` and restore it or correct `run.env` (`docs/runbooks/durable-log.md`); the next firing follows it |
| `<account>: state at reporter start: <state>`, urgent, then each open alert with its title beginning "state at reporter start:" | Class: capital-safety. This channel began with the reporter after the log's earlier events: the state file is new or was lost (moved aside, say), or you just named the channel in `-channel`. It is sent no routine history, only what is in force (after a start time reset by a clock step or a restored state file, earlier alerts the channel never took can follow too, each once): the page names the engine state and scope, an engaged kill switch, every pending cash read, the margin-cushion alarm, every open alert and, while a session is near, any failed trading unit (named with its manual row; at other hours its own alert tells you), and those open alerts repeat until acknowledged, except one for information, which is sent once. Once per channel | Read this alert's full text on the reporter's other channels and act on each open alert it lists as you would on its first page; acknowledge each with `operator acknowledge` and its full key, read on the server ([operator](operator.md), "Acknowledging an alert"). Check the account on the dashboard or with `journal-query` |
| `<account>: state at reporter start (approval from this history is blocked): <state>`, urgent | Class: capital-safety. The state at reporter start when a broker listing blocks approval from this history: it names the latest page that said so, with its title, its key (on the private channels) and every sale it names as an orderRef to check, whether or not you have acknowledged that page, so a channel that begins later is still told. Once per channel | Approval from this history is blocked: place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (`docs/manual/restart.md`). |
| `<host>: <unit> failed`, urgent, once per failure: the unit is `ti-engine@boost.service`, `ti-adapter-boost.service`, `ti-reporter@boost.service`, `ti-gateway.service` (the Gateway, whose unheld failure stops the outside heartbeat, and [server](server.md) "What can go wrong" has its row) or `ti-gateway-guard.service` (the Gateway port guard: its hook pages once, a reporter firing retries a missed page and resolves the incident only when the guard is `active (exited)`, never when it is `inactive`; no reminders or heartbeat hold, [server](server.md), "A failed unit") or `ti-data.service` (the data job, which has no reminders and never holds back the heartbeat; its page ends when a later run ends well, [server](server.md), "A failed unit"). The text names the unit, the failed run's own last journal line as the reason (or, for a run that wrote nothing, systemd's line about that run) and the manual row to read | Class: operational (capital-safety for the engine, adapter and Gateway services while a session is near; the reporter's own failure stays operational and can be held). A unit failed. For the engine, the adapter and the reporter, systemd does not restart it, though the reporter's timer runs it again within 5 minutes; systemd restarts the Gateway after most stops, but not after exit 64, 65, 77 or 78, nor after three failed starts within 10 minutes. For the data job, its timer runs it again at the next firing. Unless [held](#maintenance-windows), the `ti-unit-failed@<unit>.service` unit started by the unit's `OnFailure=` sent this incident to your own ntfy server and the alerts repository usually within a minute, at worst about 3.5 minutes with a slow journal and a held record lock ([server](server.md), "A failed unit"); Pushover follows the paging invariant above; it carries no balance, account number or secret. The page is keyed by the run that began the failure (systemd's invocation ID). Every run that fails before the unit is seen well again (a unit restarted that fails again, a reporter failing at each firing) is the same failure: no second page and no resolve-and-trigger of its incident, only (engine, adapter, reporter and Gateway; never the data job) `<host>: <unit> still failing`, no more than once per hour, or per escalation period if longer for as long as the unit stays failed, saying since when and, once two or more runs are known to have failed, how many. The reporter's every firing asks systemd for the engine's, the adapter's and the Gateway's state and run at its start too (the data job's only to page it once if the hook could not, and to end its incident when it is inactive): it pages a failure the hook missed, and forgets the page of a unit no longer failed (first sending the owed page in the next row if no channel has a recorded send of the failure page, then closing its GitHub issue and cancelling its Pushover emergency); a failure after that pages again. A reporter's own failure is resolved by its next clean firing. While an engine, an adapter or a Gateway has an unheld failure the reporter sends no outside heartbeat ping ([server](server.md), "A failed unit"). For a monitored trading unit (the engine, the adapter, the Gateway), an answer from systemd that is not evidence (an empty `ActiveState=`, or a state systemd does not define) counts as a failed check, not as the unit seen well: that firing fails naming the unit and what systemd said, sends no unit-failure backup page, reminder or resolution (the data job's included), so every open incident is kept untouched, and sends no heartbeat ping (the state-at-start page is separate and can still name a failed unit whose answer was usable), exactly as when systemctl cannot be run for a trading unit; the first firing with a usable answer decides as usual. A monitored trading unit that is starting, stopping or reloading (`activating`, `deactivating`, `reloading`) is not failed: it counts as seen well and its incident is resolved. For a unit the reporter only resolves (the data jobs, the Flex readers and the other jobs that page once, and the Gateway port guard), an unusable answer is logged and retried at the next firing, and never fails the firing or holds back the heartbeat; its incident is kept. Of such a unit's usable answers only `failed`, `inactive` or `active` decides anything: a starting, stopping or reloading one leaves its incident exactly as it is; for the port guard (whether listed as resolve-only or monitored) only `failed` or `active (exited)` decides, and every other answer leaves its incident open, though a failure of it held by a window still pages once the window has closed | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise read the unit's row in its chapter (the engine's or the adapter's; for the data job, [server](server.md), "The data job fails"), `journalctl -u <unit>` for the whole reason, then start the engine or the adapter as that row says. Nothing restarts them for you, with one exception: the Gateway healer starts an adapter again after restarting its Gateway, when IBKR's link had not come back by the end of a scheduled window ([server](server.md#the-gateway-is-logged-out), "Gateway healer"); the data job's timer runs it again |
| `<host>: <unit> failed and recovered`, routine | Class: operational (capital-safety for engine, adapter and Gateway services near a session). The reporter observed a failure and later saw the episode end, but no channel has a recorded send of the original page. The times are the failure observation and this notification. Neither tells you exactly when the unit recovered. A later failure can already be open. Sent once per such episode; if no channel takes it, the episode is kept and the page retried at later firings | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise check the unit's current state and read `journalctl -u <unit>` for the failed run. Follow the unit's manual row and check the reporter and hook journals for delivery errors. |
| `<host>: <unit> still failing`, urgent when escalated: "still failing since <time>", plus ", N failed runs" only when two or more runs are known | Class: operational (capital-safety for the engine, adapter and Gateway services while a session is near; the reporter's own failure stays operational and can be held). The unit paged as `<host>: <unit> failed` is still failed and was never seen well between: a unit that failed once and stays failed (nothing restarts it) gets this reminder no more than once per hour (or per escalation period if longer) with no count, and one that has failed again, run after run, gets it with the count of its failed runs. This is a reminder of the same failure, not a new page. It carries no journal line. It stops when the unit is seen well (a firing finds the engine or the adapter not failed, or the reporter finishes a clean firing), which resolves the incident | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise act on the first page's manual row; for the reporter, the row of its error (`journalctl -u ti-reporter@boost`), such as starting the engine once or fixing a channel |
| A trading unit failed and no page about it came | Check for a [maintenance hold](#maintenance-windows). Otherwise the hook could not reach a channel (`systemctl status ti-unit-failed@<unit>` shows it failed), or the unit failed before the hook was installed. Outside session-near hours Pushover is held back on purpose, and ntfy and the alerts repository have it. Otherwise the next reporter firing pages it (within 5 minutes), and, while a session is near, the state-at-start page names every failed trading unit | Wait for the next firing; if nothing comes, `systemctl --failed` on the server shows the unit, and the reporter's own error (`journalctl -u ti-reporter@boost`) says why it could not page |
| `<account>: the reporter cannot deliver to <channel>`, urgent, on the channels that still work | Class: capital-safety. One channel's secret is empty or malformed, or its name in `-channel` is unknown, so that channel is set aside; every alert still goes to the others, the daily summary ends with "Channels not delivering:" naming it, and the run ends with an error naming it (the rows below). For github-issues only, the cause can instead be its records in the state file: the page then says "its records in the state file are refused" and "The secrets are not at fault", and the row "repeat counts in the state file are refused" below is the one to read. Once per channel and problem. The records case ends when a firing loads no refused count under the GitHub issues channel (the count corrected, or the file replaced): that firing ends it under every name its page can have carried (the journal's account, the reporter's `-account` name, or the journal's file name), so a refused count found later pages again. The page itself is not repeated while the count stays refused, except that a firing that cannot read the journal's account keys it by the reporter's `-account` name (or, without `-account`, the journal's file name), so it can be paged a second time under that name. The run's error names the channel set aside every firing, whatever the page did. Nothing reaches the channel set aside until it is fixed | Fix that channel's line in `secrets.env` (alerts and dashboard, "Where alerts go", names each channel's), or the unit's `-channel`; the next firing delivers to it everything it missed. When the page says the secrets are not at fault, do not edit them: follow the row "repeat counts in the state file are refused" below |
| `<account>: the reporter's -channel names <channel> more than once`, urgent | Class: capital-safety. A name is given twice in `-channel`. Only its first entry is used, so delivery is as it would be without the extra one: no channel is set aside, the daily summary does not list it, and the run ends with an error naming it. Once per name | Remove the extra entry from the unit's `-channel`; the first entry is the one used. If that first entry cannot deliver, it has its own alert, the row above |
| "reporter: the ntfy channel needs TI_NTFY_TOPIC ..." or "reporter: the pushover channel needs TI_PUSHOVER_APP_TOKEN ..." or "... needs TI_PUSHOVER_USER_KEY ..." | That channel is set aside and the other still delivers (the row "the reporter cannot deliver to <channel>" above). With no channel left that reaches you, the whole run is refused before anything is sent | Fill the line in with `sudo ti-secrets edit secrets.env`; the next firing uses it |
| "reporter: TI_NTFY_SERVER must be an absolute URL such as https://ntfy.example.org" or "reporter: TI_PUSHOVER_URL must be an https URL such as https://api.pushover.net/1/messages.json (http is allowed only for a loopback host)" | That channel is set aside and the other still delivers; with none left, the run is refused before anything is sent | Correct the line, or leave `TI_PUSHOVER_URL` empty for the service's own endpoint; an empty `TI_NTFY_SERVER` is the public ntfy.sh relay, which takes incident alerts but not the daily summary |
| "reporter: the secrets file cannot be read; check -secrets-file names the credential file", or "reporter: the secrets file's line N is not KEY=VALUE" | Reported in the run's error, which never shows a secret's text; N is the line of `secrets.env`, whose number the reporter's view of it keeps ([server](server.md), "Where the secrets live"). Every line that reads is still used, so only a channel whose secret that leaves unset is set aside; with no channel left, nothing is sent | Correct that line of `secrets.env` (`KEY=VALUE`, no spaces round `=`) with `sudo ti-secrets edit secrets.env` |
| "reporter: the github-issues channel needs TI_GITHUB_ISSUES_TOKEN ..." or "... needs TI_GITHUB_ISSUES_REPO as owner/name ...", or "reporter: TI_GITHUB_API_URL must be https://api.github.com, or an https address whose host TI_GITHUB_API_ALLOW_HOST names ..." | That channel is set aside and the others still deliver (the rows above); no issue is opened | Fill in the name it gives with `sudo ti-secrets edit secrets.env` ("Alerts as GitHub Issues", the token steps) |
| "github-issues: GitHub answered 401 Unauthorized" (or 403 Forbidden, 404 Not Found, 5xx, or "rate limited"), or "github-issues: request failed" | That channel failed, so the alert is not delivered to it, and Pushover and ntfy are not held back. It is sent again at the next firing and its issue is made then; a rate limit is the same, and a firing that comes before GitHub lifts the limit fails the same way | 401: the token expired or was revoked, make a new one. 403 or 404: the token lacks Issues read and write on that one repository, or `TI_GITHUB_ISSUES_REPO` is misspelt. Otherwise wait for the next firing |
| "github-issues: GitHub's answer is larger than N bytes" | That one delivery failed and is sent again at the next firing; the firing's other alerts are still tried. The answer was larger than any page GitHub can send, so comments on the issue cannot be the cause on GitHub itself. Either something other than GitHub is answering (a wrong address, or a proxy in between), or GitHub has changed its limits. If the listing of alert issues is the answer that is too large, GitHub's deliveries are not tried for the rest of that firing | Check that `TI_GITHUB_API_URL` is unset or points at GitHub's API (the token is sent to that address), and that no proxy sits in front of it. Do not delete comments: that is not the cause |
| "github-issues: not tried: GitHub failed earlier in this firing (...)" or "github-issues: not tried: this firing's time for GitHub (the send timeout) has run out" | GitHub could not list the alert issues, ran out of `-send-timeout`, limited the rate, answered 5xx or could not be reached, earlier in the same firing, so the firing's later alerts were not sent to it. Pushover and ntfy had them first. All are sent again at the next firing | The reason in the brackets is the first failure; act on it as in the row above |
| "github-issues: more than 1000 issues carry the alert label, so the list of alert issues is incomplete and none is written ..." | The channel fails every firing and writes nothing, since an issue it could not see would be opened twice. ntfy still receives each alert, and Pushover follows the paging policy, but each such firing fails the reporter's unit (its failure page) and sends no outside heartbeat ping. The reporter takes the `alert` label off every issue it resolves (and adds `alert-resolved`), so what fills the list is issues you closed by hand, and single-event alerts you have read | Remove the `alert` label only from closed alert issues whose incident is over, such as a single-event alert you have read (filter `label:alert is:closed`, select, Label), until fewer than 1,000 carry it. Leave the label on an issue you closed by hand while its alert still repeats (not yet acknowledged): without it the reporter cannot see that issue |
| "github-issues: issue has more than 1000 comments, so whether this delivery was made cannot be told and nothing is written" | That issue takes no more comments, so its repeats and reminders fail on GitHub every firing; Pushover and ntfy still get them, but each such firing fails the reporter's unit (its failure page) and sends no outside heartbeat ping | If the phone shows `[redacted]`, [find the full key on the server](#account-numbers-on-the-phone). Run `operator acknowledge` with the full key to stop repeats. The issue then closes, with no closing comment and with its `alert` label taken off, and the alert's next incident opens a new issue that does not name it (find the closed one by the label `alert-resolved`) |
| "github-issues: resolve: ... (given up after 3 firings: the next incident opens a fresh issue)" | GitHub refused, three firings running, to close the issue of a broken history made whole, a restored log cleared, an incomplete-read page or an unreadable incomplete-read record's notice. The reporter stops trying, so the fault's next incident is not held back: it opens a new issue that names the old one | Close the issue it names by hand |
| "github-issues: the close-retry record github-issues\|close-tries: of an unknown family (key hash <hash>) is refused: it names no alert of a family whose close is retried, so it closes nothing" | The state file holds a record to retry closing an issue that the reporter never writes: it names an alert outside the four kinds whose close-retry records are acted on (a broken history, a restored log, an incomplete read, an unreadable incomplete-read record), such as an engine-state incident. The record's key is never printed, since it can hold an account number: `<hash>` is the first 12 characters of the key's SHA-256. The state file is damaged. The record closes nothing and is kept, every alert is still sent, and every firing fails naming it, so the reporter's unit fails (its failure page) and no outside heartbeat ping is sent | Don't move the state file on your own: a new state file starts from the firing that creates it and treats everything logged before as history, so one-shot alerts (an order refusal, say) logged since the last firing are never sent. Keep the file as it is for diagnosis, and ask for the damaged record to be removed from a checked copy that keeps every other record. The alerts keep going out meanwhile |
| "github-issues: the close-retry record github-issues\|close-tries: of family <family> (key hash <hash>) is refused: its count <n> is out of range, so it closes nothing" | The state file holds a record to retry closing the issue of one of the four retried kinds of alert with a count no firing writes: 3 or more (the record is dropped at 3). The state file is damaged. The issue is neither closed nor given up, even if this firing cleared the fault; the record and the alert's delivery record are kept, every alert is still sent, and every firing fails naming it, so the reporter's unit fails (its failure page) and no outside heartbeat ping is sent. The key is never printed: `<hash>` is the first 12 characters of its SHA-256 | Keep the file, and ask for the damaged count to be set to 0 in a checked copy that keeps every other record; never remove it. The record is the issue's pending close: at 0, the next firing closes the issue, and if the fault is back, the firing after opens a fresh issue. A removed record loses that close, so a fault that came back is absorbed into the old issue and does not notify you |
| "reporter: <n> repeat counts in the state file are refused, kept and not used (<file>): repeat count out of range" or "...: repeat count without a matching delivery key" (both, joined by a comma, when both are found), and once `<account>: the reporter cannot deliver to github-issues` when a refused count is under that channel | The account's state file holds a repeat count below zero or at the largest number the reporter can hold, or a channel's repeat count whose delivery key is missing from `keys`, which no firing writes. The state file is damaged. The count is never used and is kept in the file as it was. On ntfy and Pushover that alert's next repeat is counted as if it had taken none, so it is still sent; for a count without its key, the alert is sent as a first page and its delivery is recorded as any other, beside the count kept as it was. The reporter never drops or rewrites a refused count itself, even when the alert's incident ends: it stays in the file until it is corrected. Neither ntfy nor Pushover sends a repeat number, so once that delivery is recorded the count no longer lacks its key and later firings read it as an ordinary count; only the firings that found it without its key fail, so act on the first failure page. A count colliding with an alert's paging clock (`observed` or `escalation`) is refused the same way, and the clock is saved, so a delayed page comes due on time. The rule for a count without its key applies to the account's state file only; the shared unit-failure record reads such a count as before. When the count is under the GitHub issues channel (a repeat's comment, a close retry, an issue left open, the closed-check cursor), that channel is set aside at every firing: nothing is written to GitHub or recorded as delivered there, and its open issues are neither commented on, closed nor replaced until the count is corrected. The set-aside alert says "The secrets are not at fault" and that its records are refused, and the run's error also says "reporter: the github-issues channel is set aside: ...", so the channel is named even when no other channel is left to page it. Every page is still sent on the other channels and recorded. Every firing that finds such a count fails with this message, so the reporter's unit fails (its failure page) and no outside heartbeat ping is sent. The record's key is never printed | Don't move or edit the state file on your own; keep it for diagnosis, and ask for the damaged count to be corrected in a checked copy that keeps every other record. Correct a GitHub issues count, never just remove one that is not named below as removable: a removed count is read as none, so the GitHub issues channel would take its next repeats as already posted and silently skip that many comments. A repeat count (a repeat's comment) is set to the highest repeat number among the `ti-alert-delivery:` markers on that alert's issue, never to the number of comments. Each repeat comment the reporter posts carries such a hidden marker, holding the alert's key hash and its number, and the reporter posts nothing for a repeat whose marker is already there: after a gap (a deleted comment, a skipped repeat) the number of comments is too low, and the next repeat would be recorded as sent but never posted. The alert's issue is the newest issue labelled `alert` that carries the alert's `ti-alert-key:` marker; count only the reporter's own comments, and only delivery markers with the same key hash as that marker. If the issue has no repeat comment, the count is 0. If the markers cannot be read, or cannot establish the highest number (a marker is unreadable, or two issues could be the alert's), leave the file as it is and stop for a person: GitHub stays set aside and the other channels keep paging meanwhile. The other GitHub issues records: an "issue left open" record is set to 1; a closed-check cursor (`closed-cursor:...`) is set to 1 or removed (its next closed checks then start from the first record); a close-retry count is set to 0, never removed, as for the close-retry record out of range above (one of an unknown family is removed, as for the refused close-retry record above). A count under ntfy or Pushover is set to 0 or removed: neither sends a repeat number, and its next repeat is counted as if it had taken none either way. A count "without a matching delivery key" cannot be corrected by its number alone. Under ntfy or Pushover, remove it: the next page is a first one. Under the GitHub issues channel (a repeat's comment), the evidence is on GitHub: the issue the reporter opened for the alert carries a hidden `ti-alert-key:` marker, and each repeat comment a `ti-alert-delivery:` marker with its number. If that issue exists, the checked copy adds the key back to `keys` and sets the count to the highest repeat number among its delivery markers, found as above (0 when it has no repeat comment). If no issue for the alert exists, the count is removed, and the next firing opens one. If GitHub cannot show which issue, if any, belongs to the alert, leave the file as it is and stop for a person: GitHub stays set aside and the other channels keep paging meanwhile. The next firing then delivers to GitHub as before and ends the set-aside incident under every name its page can have carried (the journal's account, the instance's `-account` name, or the journal file's name): the page's delivery records are dropped on every paging channel before that firing sends any page, whether or not the channel works, and the end is saved at once, so a later refused count pages again on every channel, ntfy and Pushover included, even while Pushover is set aside or the cancel below is still pending. Only the Pushover emergency's receipt is kept: after that firing's pages, the set-aside page's Pushover emergency is cancelled. A cancel that fails or gets no answer fails the firing with "the records set-aside page's emergency was not cancelled, kept to retry"; that one, or one not sent because Pushover is set aside (the firing then fails on that channel), is kept, and the following firings try it again until it succeeds or Pushover's own expiry has stopped the emergency, whether or not the count is refused again; a firing stopped before the save or the cancel leaves the next firing to end the incident and cancel. The cancel stops only the emergency of the ended incident, never a new page sent for a count refused again. The alerts keep going out on ntfy and Pushover meanwhile |
| "github-issues: GitHub's listing named an issue without its number or its state" | GitHub's answer was not one the reporter can trust, so nothing is written to GitHub that firing | Usually clears at the next firing; if it persists, check `TI_GITHUB_API_URL` points at GitHub's API |
| "github-issues: GitHub did not name the token's user", or "github-issues: GitHub named a comment without its author, so whether this delivery was made cannot be told and nothing is written" | The reporter cannot tell its own comments from others', so a delivery that must check them (a repeat, a reminder, a close, or a first delivery whose earlier issue is closed) writes nothing; the token's user is asked once a firing, so every such delivery that firing fails at once. A first delivery with no earlier issue still opens its issue | Usually clears at the next firing; if it persists, check `TI_GITHUB_API_URL` points at GitHub's API |
| "ntfy: server answered 403 Forbidden" (or another status), "pushover: server answered 400 Bad Request", "pushover: the answer did not acknowledge the message", or "post failed" | That channel failed, so the alert is not delivered, even if the other channel took it. Only the failed channel is retried, at every firing, until it takes the alert | A wrong topic, server, token or user key: correct `TI_NTFY_TOPIC`, `TI_NTFY_SERVER`, `TI_PUSHOVER_APP_TOKEN` or `TI_PUSHOVER_USER_KEY` in `secrets.env`. A network fault clears by itself |
| Pushover took the message, but your phone shows nothing | Both channels accepted the alert, so the reporter counts it delivered. What your phone does with it is up to the Pushover and ntfy apps | Check the Pushover app's notification settings (and iOS's, including Critical Alerts, [server](server.md), "The pager"), and that the ntfy app is subscribed to exactly the topic (and server) in `secrets.env` |
| "reporter: the state file is unreadable and is not reset, since a new file forgets which alerts are open (<file>): ...", or "reporter: read state: ..." (the account's own state file, such as `boost.reporter.json`, could not be read at all: damaged, not the state's format, permission denied, a disk error) | The run stops, every firing, before anything is sent or recorded: none of the log's alerts, no failed-unit check, no clock check, no Gateway check, and no heartbeat ping. The reporter's own unit fails and its failure hook pages that. This file holds only this account's delivery state (which alerts are open, what each channel took, the baseline), not the failed-unit record; nothing is resolved or held until the file can be read again | If the file is damaged or not the state's format, move it aside; if it cannot be read for access or I/O reasons (permission denied, a disk error), the state may be valid: fix the access or the disk and leave the file in place. To move it aside, for example: `sudo -u ti-trader mv /var/lib/trend-investing/reports/boost.reporter.json /var/lib/trend-investing/reports/boost.reporter.json.bad`. The next firing starts a new state file, which sends none of the log's routine history but pages, once per channel, the state at reporter start and every open alert (see "The delivery rules"); the open alerts then repeat until acknowledged. `unit-failures.json` is not touched by this |
| "reporter: the host clock state <file> is unreadable and is not reset, since a reset forgets a page already sent: ... count out of range" | A repeat count or the consecutive failure count in `host-clock.json` is negative or at the largest number the reporter can hold. The clock check still runs and its page still goes, and the refused count is kept in the file. A refused consecutive failure count makes a failed check page at once, with a page that says the run of failures is not known. A refused repeat count alone keeps the rule of two failed checks in a row. A refused repeat count under the GitHub issues channel sets that channel aside: it gets no comment until the count is corrected, while the other channels page. Every reporter on the host shares the file, so every firing on the host fails and no heartbeat ping is sent until it is corrected. The same line without "count out of range" is a file that cannot be read at all: then the clock check is not made | Correct the count in place if you know its value. Otherwise move the file aside, for example `sudo -u ti-trader mv /var/lib/trend-investing/reports/host-clock.json /var/lib/trend-investing/reports/host-clock.json.bad`, and accept that the next failure may page again and that the failure count starts again. For an access or disk error, fix that and leave the file in place. Run the clock check by hand meanwhile ([server](server.md), "The clock") |
| "reporter: the gateway state <file> is unreadable and is not reset, since a reset forgets a page already sent: ... count out of range" | A repeat count in `host-gateway.json` or `host-gateway-<instance>.json` is negative or at the largest number the reporter can hold. The Gateway check still runs and a due Gateway page still goes, and the refused count is kept in the file. A refused count under the GitHub issues channel sets that channel aside: it gets no comment until the count is corrected, while the other channels page. The firings of the reporter that checks that Gateway fail until it is corrected. The same line without "count out of range" is a file that cannot be read at all: then the Gateway check is not made | Prefer correcting the count in place: as `ti-trader`, set the refused count to the number of repeats that channel has had (count the "Still open (repeat N)" comments on the open issue for `github-issues`; if unsure, use a lower number, which may repeat a page but never misses one), and keep every other field. A firing saving at the same moment can overwrite the edit, so check that the next firing no longer reports the error. Moving the whole file aside is a last resort, and it loses far more than the count: the open outage and its start (`logged_out_since`), whether it was opened by the restart rule alone (`restart_only`), the guarded remedy for an IBKR outage (`ibkr_unreachable`), a pending resolution (`resolving`), every channel's delivery record and every Pushover emergency receipt. The next firing then treats any outage as new (its timing and the restart baseline restart), may never close or resolve the incident already paged, and cannot cancel its emergency. Before moving it aside, check the Gateway by hand ([server](server.md), "The Gateway is logged out"), and after, close by hand any alert issue the reporter can no longer resolve and acknowledge any Pushover emergency still sounding. For an access or disk error, fix that and leave the file in place |
| "reporter: the state file is unreadable and is not reset, since a new file forgets which alerts are open (<file>): ...", or "reporter: read state: ..." where `<file>` is `unit-failures.json` (the shared failed-unit record could not be read: damaged, not the record's format, not a regular file, permission denied, a disk error) | The firing is not stopped: the account's own state file is read as usual, the log's alerts are delivered and recorded, and the clock and Gateway checks still run (a Gateway outage still pages; only its maintenance-hold bookkeeping in this file fails, and the error is reported). The firing's unit check and the failure hook, though, cannot use the record: each still pages every failed trading unit unrecorded, on every channel, saying the record could not be read (no all-clear follows). The firing then fails with the read's error and sends no heartbeat ping, and the reporter's own failure hook pages that. Every reporter firing (each account's reporter, about every five minutes) tries these pages again, so ntfy and Pushover (at any hour) notify you each time. The alerts repository keeps one issue per failed run of a unit, but every unit a timer runs again (the reporter itself and every timer-run job the hook pages) fails as a new run each time, and a run systemd named no invocation for is named by its page's time, so each of those can open a new issue at every failing run, as often as its timer fires (every minute for `ti-network-watchdog`); the hook pages the reporter's own failure too. Nothing is resolved or held until the file can be read again; that ends the unrecorded pages, and a unit still failed is then paged through the record as usual | If the file is damaged or not the record's format, move it aside; if it cannot be read for access or I/O reasons (permission denied, a disk error), the record may be valid: fix the access or the disk and leave the file in place. To move it aside, for example: `sudo -u ti-trader mv /var/lib/trend-investing/reports/unit-failures.json /var/lib/trend-investing/reports/unit-failures.json.bad`. The next unit check or hook starts a new record, which forgets every open unit failure, held failure and handled run: a unit that is still failed is paged again as a new failure, and a late hook for a run that already recovered may page once more (a repeat, never a missed page). It also forgets what each channel took for the unit pages sent before the file broke. A unit still failed on the same run that systemd named an invocation for is paged again under the same key: its open issue in the alerts repository is taken up again and closed as usual when it recovers, so never close an issue by hand while its unit is still failed. A run that is not paged again under its earlier key (one that recovered while the file could not be read, a timer-run job whose next failure is a new run, or a run systemd named no invocation for, which is paged again under a new name taken from its page time) has nothing left to close its issue or cancel its Pushover emergency: once its unit is running again, close that issue yourself and acknowledge any such emergency in the Pushover app (it also ends by itself after 30 minutes). Do not replace it with an empty or hand-made file, and do not expect it to reset anything in the account's state file: the account's baseline and open alerts stay as they are |
| "reporter: write state: ..." | Alerts may have gone, but were not recorded, so the next firing sends them again. A write that failed before or between the account's alerts, or between two channels of one alert, did not hold them back: those sent after it, on every channel, went with titles starting "Reporter state not saved." (row below). The same error can come from a firing that sent nothing (every channel unavailable, or `run.env` unreadable) whose clock-step correction could not be saved, or from a folder flush that lost no delivery record ([server](server.md), "After a clock step"). If the reporter cannot save a failed clock check, it pages immediately. The title starts with "Reporter state not saved.". Below two failures in a row, the full text also says the run of failures could not be saved. This avoids a one-firing delay if only the first write is lost and the next check starts the count at one again. At two or more, the page states the known count and carries only the usual save warning. A Gateway session notice also goes on time with the save warning. These pages may repeat while writes fail. The firing fails and sends no heartbeat ping | Free disk space, or fix the folder's owner (`ti-trader`) |
| An alert whose full notice and Pushover title start "Reporter state not saved.", and whose text ends "The reporter's state could not be saved. Its folder could not be flushed to disk, ..." or "The reporter's state could not be saved. A write to its state file failed, ...", or, for the clock page, "The reporter could not take the host clock state's lock, ...", or, for a unit-failure page or reminder, ends "The unit-failure record could not be saved, so this page may repeat and no all-clear may follow; acknowledge it by hand." | The alert itself is real: handle it by its own row, with the prefix left off. The reporter could not flush its state folder to disk, or could not write its state file (a clock-step correction, an expired receipt pruned, a channel added, a clock check, a Gateway session cursor, or a delivery record), before this alert, which can be an account alert, the clock page or a Gateway session notice, so it may be sent again, and if a channel's start time was reset after a clock step the earlier time could return and hide later alerts; the firing fails without pinging the outside heartbeat. An issue opened during such a firing keeps the prefix in its title for the incident's life, even after the folder is healthy again | Check the reporter's output and the state folder's free space and owner (`ti-trader`). A later page may repeat this one. For a unit-failure page or reminder, the unit-failure record (`unit-failures.json`) could not be saved, so the page may repeat and no all-clear may follow: acknowledge it by hand. A Pushover emergency sent by such a firing may not be cancelled when its incident ends, since its receipt was not saved: acknowledge it in the Pushover app |
| "<account>: the daily summary has no channel: name your own ntfy server" on your channels, and "reporter: Incident alerts are unaffected, but the daily summary is not sent ..." in the unit's output | Every alert still goes. The summary does not: no ntfy server of your own takes it (ntfy is not in `-channel`, or `TI_NTFY_SERVER` is empty or the public ntfy.sh relay, or the ntfy channel was set aside). Said once. The run does not fail for this, but a channel set aside fails the run naming it, as in the rows above. Pushover never takes the summary | Set up your own ntfy server ([server](server.md), "Your own ntfy server"), put its URL in `TI_NTFY_SERVER` and keep `ntfy` in the unit's `-channel`. Until then read the summary on the dashboard |
| The daily summary stops arriving on your phone while incident pages still do | The ntfy channel failed for the summary (your server stopped, the phone left the tailnet, or Tailscale is down on the server) and the run ended with an error naming `ntfy:`. The summary is tried again at every firing | `systemctl status ti-ntfy` on the server; the phone must be signed in to Tailscale. Incident pages are not affected: they go to Pushover as well |
| "reporter: the daily summary was not sent: ..." | Every alert still goes and is remembered; the summary is tried again at the next firing | Read the record it names with `journal-query`; if the record fails its checks, the log is damaged (row above on reading the journal) |
| The repeats keep coming after you ran `operator acknowledge` | The engine records an acknowledgement only from its operator inbox, at its next input from the adapter, so with the engine stopped the repeats continue until it runs. One the engine refused leaves a `.refused` note in its notes folder (`operator-notes`, beside the inbox); one for another account, or for a key with a typing slip, is recorded and does nothing | Check the engine is running and read any `.refused` note; record the acknowledgement again with the right account, the current time and the full key ([operator](operator.md), "Acknowledging an alert"). If the phone shows `[redacted]`, [find the full key on the server](#account-numbers-on-the-phone). |

### The dashboard

| What you see | What the program does | What you do |
| --- | --- | --- |
| The page says "journal unavailable" | The log could not be read: missing, not readable, or a record that fails its checks. The page and `/api/summary.json` show no figure | `systemctl status ti-dashboard`; check the engine's log folder (`/var/lib/trend-investing/engines/boost`) holds the logs. The reporter's "cannot read the journal" alert names the reason when a record is bad |
| An account's card says "<account>: no run yet: the engine has not started a run" | The account's engine folder holds no log: its first run has not started. The other accounts show as usual | Nothing, if you have not started that engine. Otherwise check the folder is the engine's (`/var/lib/trend-investing/engines/<instance>`) and start it ([restart](restart.md)) |
| An account's card says "<account>: the engine started a run but recorded nothing past its header" | The folder holds only logs with no record past their header: a start that crashed before it recorded its configuration, not a first start. Nothing is alerted for it | Check the engine (`systemctl status ti-engine@<instance>`). If it is not running, start it again ([restart](restart.md)) |
| An account's card says "<account>: journal unavailable" or "<account>: journal does not verify" | The same causes as the whole-page messages below, for that account's current log only | As for the whole-page messages below |
| The page says "journal does not verify" | The log's fingerprints fail, or its records name different runs. No figure is shown | Never edit the log. Runbook `docs/runbooks/durable-log.md`, "A log that cannot be read" |
| The equity card says "history unavailable: the chain of runs is broken between <log A> and <log B>" | The page follows each run's approval back to the first run, and one link fails: an earlier log is missing, is not the log the approval named, is another account's, records a reconciliation result as an input, holds no approval outside a dry run, is a dry-run log holding nothing past its configuration, or the approvals loop. A break at one log, "broken at <log>", is that log's own approval: out of its place, more than one, unreadable, or one the engine did not apply (not its own record, of another configuration, strategy version or account, of the other strategy, or an IRA approval its run did not accept); keep that log unchanged and stop for a person, as no restore mends it. The exception is an IRA log whose otherwise well-formed approval its run accepted none of (`its run refused its approval ... and accepted none` in the chain's reason): follow [restart](restart.md)'s row for that refusal (check the log's identity, then move it unchanged into the quarantine folder and approve the run before it). An approval refused for its place or contents keeps "keep the log unchanged and stop for a person", even when its run accepted none. The rest of the page is the current run's, as always; the equity comparison is drawn from the first intact run, and the card says where it starts | If the reason says the earlier log repeats a key, leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (`docs/runbooks/durable-log.md`, "A log that repeats a key"). Do the same if the reason says the earlier log records a reconciliation result as an input: the engine wrote it that way, so no backup mends it ("The history across restarts", above). Otherwise, before any restart, restore the named earlier log from a backup of it as the engine wrote it, beside the others, keeping its modification time and owned by `ti-trader` (`sudo rsync -a --chown=ti-trader:ti-trader`, or `sudo cp -p` then `sudo chown ti-trader:ti-trader`; "The history across restarts", above, and `docs/runbooks/durable-log.md`), and check with `ls -l --time-style=full-iso` that it is older than the current log and owned by `ti-trader`. If it cannot be recovered, the history starts at the first intact run from then on, and the page says so. Never put back a log moved into `quarantine/`, and never edit or delete a log |
| The page says "<restored log> looks newer than the current run <log>; fix its modification time before the next restart" | A log the chain names as an earlier run is newer by modification time than the current run, usually restored with the time of the restore. The page still shows the current run, found by the chain; the engine, which finds the latest run by modification time, would take the restored log for the latest run at its next start | Before any restart, restore it again with `sudo rsync -a --chown=ti-trader:ti-trader` (or `sudo cp -p` then `sudo chown ti-trader:ti-trader`) from the backup, or `sudo touch -d '<the backup's own time>' <restored log>` (the time `ls -l --time-style=full-iso` shows for the backup copy, so the folder is back in its true order), and check with `ls -lrt --time-style=full-iso` |
| The equity card says "history since <date>, the first <mode> run" | The chain of runs holds runs of another mode (a dry run before paper, or paper before live) before the current mode's. The chain is whole; the comparison holds only the current mode's runs, from the first of them | Nothing: a live account's figures are compared from its first live run |
| The equity card says "history since <date>, the first <mode> run since the mode last changed; the <mode> runs before that change are not included" | The mode changed and came back (paper, then live, then paper again). The chain is whole; the comparison holds only the current mode's runs since the latest change, so the earlier runs of the same mode, before the run of another mode, are left out | Nothing, if you meant to return to that mode: the comparison starts again at the return |
| The equity card says "the run is starting; no history yet" | The current log holds only its configuration: a dry run still starting, such as its first run waiting for its first input. No other log names it, so it is no break, and nothing is alerted | Nothing: the line goes once the run records its next input. If it stays, check the engine and the adapter are running (`systemctl status`) |
| The equity card says "the run started but recorded no approval; if the engine is not running, resume it with its approval (see the manual's "Restarting an engine" chapter, docs/manual/restart.md)" | In paper or live the engine records the run's approval itself, straight after its configuration, so a log that stays at its configuration is a start that crashed before its approval was recorded. Nothing is alerted for it | Check the engine (`systemctl status`). If it is not running, resume it with `-resume` and the `-approval` it was started with ([restart](restart.md)) |
| The page shows a previous run after a restart | It should not: the page finds the current run, the newest link of the chain, on every request. If it does, the dashboard is an older build that still reads `TI_RUN` at start | Install the current build and restart the dashboard once (`sudo systemctl restart ti-dashboard`); after that no restart is needed |
| The equity card or the summary says "deposits and withdrawals not yet recorded: the comparison assumes none ..." | No ledger was given (`-cash-ledger`), or the Flex reader has not written one yet. The comparison runs, but a deposit or withdrawal counts as the account's own gain or loss | If you have moved no money since the first paired day, nothing. Otherwise turn the Flex reader on ([reconciliation](reconciliation.md), "Deposits and withdrawals, read from IBKR") and check the unit passes `-cash-ledger` with the reader's path |
| The equity card or the summary says "deposits and withdrawals not readable (<why>): the comparison assumes none ..." | The ledger exists but cannot be read (not readable by `ti-trader`), or a line of it is not a cash movement as the Flex reader writes it, or does not end with a whole line. Nothing of it is used, never a part | The Flex reader stops on the same ledger: follow its status file ([reconciliation](reconciliation.md), "What can go wrong"). Never edit the ledger by hand |
| The equity card or the summary says "SPY price return only: dividends not counted" (or "price return only for <from>–<to>") | Some or all of SPY's bars in the period are of the older form, which carries no dividend-adjusted price, or the adjusted price's base changed between two runs on that step, so the SPY side leaves those dividends out | Nothing to do for a period already recorded; bars from the current market-data job carry the adjusted price. If new days still say so, check the data job ([market data](market-data.md)) |
| The equity card or the summary says "ledger not accepted: it belongs to <x>, not <y>" | The `-cash-ledger` named is in another account's `flex/<instance>` folder than the engine folder it is paired with. Nothing of it is read, and the comparison assumes no transfer | Correct the unit's `-cash-ledger` to the account's own `/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl` ("Running the dashboard", above) |
| The equity card or the summary says "deposits or withdrawals from the last two trading sessions may not be recorded yet; a transfer appears in the summary two trading sessions after it posts (a Friday transfer on Tuesday's)" (or "how far the Flex reader has recorded is not known ...") | The Flex reader has not yet read the summary's day: it runs each weekday morning (5:30 New York, again at 6:30 and 7:30), and IBKR may post a day's transfer only after its own end-of-day processing. A transfer from the last two trading sessions is not in the comparison yet; it is in the summary two trading sessions after it posts (a Friday transfer on Tuesday's) | Nothing, if a later line says the day is recorded. If "not known" stays, check the reader's status file ([reconciliation](reconciliation.md), "What can go wrong") |
| The equity card or the summary says "the recorded withdrawals reached or exceeded the SPY shadow's value on <date>; dollar figures are not meaningful after that day" (or "... dollar figures restart from <date>") | Your recorded withdrawals took the SPY shadow account to zero that day, so its dollar figures (the gap and the dollar line) mean nothing until your next deposit restarts it; the verdict, which is time-weighted, stays | Nothing to fix: it is a true statement of the record. If the withdrawal was not yours, check the ledger's transfers against IBKR's activity ([reconciliation](reconciliation.md)) |
| It will not start: "dashboard: -cash-ledger ... must be SOURCE=PATH ...", "... names ..., which is no -journal or -engine-dir", "... is given twice for ..." or "... names no ledger file" | It refuses to guess which account a ledger belongs to; a `-journal`'s ledger is always named | Name each ledger as `SOURCE=PATH` with SOURCE exactly the `-engine-dir` or `-journal` it belongs to ("Running the dashboard", above) |
| The IRA's card lists "Dividends skipped for want of an exchange rate" | The data job found no usable European Central Bank rate for those dividends, left them out of the stocks' adjusted prices, and recorded each (ticker, ex-date, currency, why). Those stocks are left out of the rankings that reach the ex-date; nothing is alerted | Nothing, if the stocks are not ones you hold. A currency "not covered" will not gain a rate: the stock stays out until its window passes the ex-date. "No usable fixing within 5 days" clears by itself once the bank's rate is recorded ("Dividends skipped for want of an exchange rate", above) |
| The IRA's card says "the skip record cannot be read" | The data job's skip file is unreadable to `ti-trader`, holds a line of a version the dashboard does not know, or its lines do not all carry one valid session date. Some skips may not be shown | Check the file named by the unit's `-skipped-dividends` is the data job's (`/var/lib/trend-investing/data/streams/<instance>/skipped-dividends.jsonl`) and that the dashboard is the build matching the data job. Never edit it by hand |
| It will not start: "dashboard: -skipped-dividends ... must be SOURCE=PATH ...", "... names ..., which is no -journal or -engine-dir", "... is given twice for ..." or "... names no skip file" | It refuses to guess which account a skip file belongs to | Name each as `SOURCE=PATH` with SOURCE exactly the `-engine-dir` it belongs to |
| An account's card says "waiting for a complete IBKR reading since <time> (<n> attempts, latest read <time>)" | The account's adapter has had no complete reading of positions or cash since its start or reconnect. It reads again on its own and sends nothing to the engine or IBKR until one is complete ("The adapter's wait on the card", above) | Check IB Gateway is logged in and reaches IBKR's servers (`docs/runbooks/gateway-login.md`), and that the adapter is running (`systemctl status ti-adapter-boost`, or `ti-adapter@<instance>`): one stopped by hand, or failed, can leave the line up. A latest read more than about 30 minutes old (the longest wait between reads) means the adapter has stopped, or its link to the Gateway is down or the Gateway is in its nightly restart. Never edit or remove the record |
| An account's card says "adapter reading state unknown (<why>)" | The adapter's incomplete-read record is there but cannot be read or is not whole, or the adapter's folder is missing or cannot be reached, or the unit pairs the account with another account's record ("belongs to <x>, not <y>"), so the card cannot say whether the adapter waits | Read the adapter's journal for "waiting for a complete IBKR reading". Check the folder's owner and mode with `sudo ls -la /var/lib/trend-investing/adapters/<instance>/` (ti-trader), and tell the developer with the card's text. For "belongs to", correct the unit's `-incomplete-read` to the account's own folder. Never edit or remove the record |
| It will not start: "dashboard: -incomplete-read ... must be SOURCE=PATH ...", "... names ..., which is no -journal or -engine-dir", "... is given twice for ..." or "... names no incomplete-read record" | It refuses to guess which account a record belongs to | Name each as `SOURCE=PATH` with SOURCE exactly the `-engine-dir` it belongs to |
| An account's card says "Data job (<unit>): last run unknown (<why>); not shown as success" | The dashboard could not run `systemctl show` for the unit, systemd answered something that is not evidence, or the unit is not the account's own data job ("The data job's line", above). The other lines it can show are the summary's. A success line ending "the sessions it recorded are not shown here" is by design: the dashboard reads no journal, and the reporter's daily summary shows the sessions | Run `systemctl status <unit>` yourself. If every card says "systemctl show failed or its answer could not be read", check whether `systemctl show` failed, the bus did not answer within 4 seconds, or the output was malformed (server.md, "A failed unit"). Check `systemctl cat ti-dashboard` has the right `-systemctl` path (a `-data-job` value never shows this: a name that is not a data job unit stops the dashboard at start, and another account's unit shows "not the data job of"), check that systemd itself answers (`systemctl is-system-running`), and tell the developer. Do not add a journal group to the unit. For "not the data job of", correct the unit's `-data-job` |
| An account's card says "Data job (<unit>): ... FAILED ..." | The account's last data job run failed; it was paged when it failed | As for the summary's line: `journalctl -u <unit>` gives the reason ([market data](market-data.md)) |
| It will not start: "dashboard: -data-job ... is not a data job's unit ..." | Only `ti-data.service` and `ti-data@<instance>.service` are asked of systemd | Correct the unit's `-data-job`, naming it as `SOURCE=UNIT` like `-incomplete-read` |
| It will not start: "dashboard: ... is neither loopback nor a Tailscale address ..." or "... is not an address of this host's Tailscale interface" | It refuses to listen anywhere but loopback or this machine's own Tailscale address | Use `-addr 127.0.0.1:8088` (the unit's) and publish it with `sudo tailscale serve --bg 8088` |

### The triage job

`/Users/ti-triage/triage/triage.log` on the Mac mini shows every poll's
error and the job's notices; a quiet log proves neither that the job runs
nor that nothing was analysed ("Its log", above).

| What you see | What the program does | What you do |
| --- | --- | --- |
| No triage comment appears on a new alert issue | Possible causes: the job is off (the `OFF` file, or launchd's job is not loaded), the Mac mini is asleep or off the tailnet, the token expired, or the issue is not the reporter's (another author, or no hidden key line), or it was opened before the job was first switched on. The alert itself is unaffected: Pushover and ntfy have it | Read the log. `sudo launchctl print system/com.trendinvesting.triage` shows whether launchd runs it. Check `-alert-author` names the reporter's GitHub user if the two tokens belong to different users |
| "triage: off (/Users/ti-triage/triage/OFF exists); nothing read, nothing written" in the log | Every poll does nothing while the file is there | Delete the file to switch the job back on |
| "triage skipped: daily limit" on an issue | The day's `-daily-cap` sessions were made, so this issue was not analysed, and never will be | Read the alert and its journal yourself. Raise `-daily-cap` in the plist only if the cost is worth it |
| "triage failed: ..." on an issue (the analysis failed, ran past its time, named no known kind, or did not finish) | That issue's one session is spent; it is not tried again | Read the alert and its journal yourself, and the log for the reason |
| "triage: issue #N: no session was started, and the issue is tried again at the next poll: gate unavailable: ..." in the log | No session was started and nothing was spent: the gate's user `ti-triage-gate` (a user of its own, not `ti-triage`, not root), `/usr/bin/sandbox-exec`, the `sudo` rule (both its lines: `sudo -l` must allow the `pkill` line exactly), `netstat`, or the gate's folder (`-gate-dir`, the job's own, mode 750) is missing or wrong, and the gate never runs the session's code without them | Set the gate up again (runbook, "2. The alert triage job", steps 2 and 3); the issue is analysed at the first poll after |
| "triage: issue #N: the repository could not be prepared ..." in the log | The fetch of `main` or the module downloads failed: no session was started and nothing was spent | Check the Mac mini's network; the next poll tries again |
| "triage: issue #N: gate unavailable: ..." in the log after a session | The gate could not run a fix's red or green check, or serve the session's own commands (its run folder or the job's socket failing), or end the gate user's processes after one: the issue is analysed again at the next poll, once; a second time its comment says "No fix PR was opened: gate unavailable" | As for the gate's row above |
| "**Journal slice.** The journal slice did not cover the alert's run and time" in a comment | The run that raised the alert, the alert's own account's, does not span it in the slice (the run was replaced since, the dashboard serves another account, or the alert is one no journal raises, such as a failed unit), so the session was told and worked from the alert alone | Read that run's journal yourself with `journal-query` on the server |
| "**Fix.** No fix PR was opened: ..." in a comment | The session found a code defect, but its change failed a step of the gate: a file outside the Go code and `docs/`, a binary, no test, only tests, no new test function, the new test did not fail by name before the fix, the check failed, it held an identifier, or the push or the PR failed. Nothing was opened; if the push worked, the branch `triage/alert-<issue>` is on GitHub | Treat it as a defect report: fix it the normal way, or delete the branch |
| "triage: issue #N: the job was stopped during the session" in the log | The job was stopped (a SIGTERM, or `launchctl bootout`) while Claude worked: no comment, and the next poll analyses that issue again, once | Nothing; if it happens twice the issue gets "triage failed: the analysis did not finish" |
| "triage: list the alert issues: more than 1000 issues carry the label ... and are open and opened since the job began" (or "... and are closed in the last 30 days") in the log | More than 1,000 issues of one label in one set, open since the job was first switched on or closed in the last 30 days: no poll analyses anything, since the job does not act on part of a listing. Issues closed longer ago do not count towards the 1,000, but the listing as a whole also fails past 100 pages of 100 | Something may be raising alerts in a loop, so look at the reporter first. Then move `/Users/ti-triage/triage/state.json` aside: the next poll starts a new record from that moment, issues already analysed are recognised by their comments, and older ones are left for you |
| A draft PR from `triage/alert-<issue>` | The job's proposed fix, tests first, never merged by the job | Review it; mark it ready to start the review bots and the merge gate, or close it |
| "triage: the state file is not understood, so nothing is done (...)" or "the state file cannot be read" | No poll runs: the record does not parse, or lacks a field or breaks a rule (no start, a day that is not a date, no count of calls or one below zero, no issues' records), and without it the job cannot tell which issues it already made a session for | Move `/Users/ti-triage/triage/state.json` aside. The next poll starts a new record: issues already analysed are recognised by their comments; one opened before that poll is left alone |
| "triage: issue #N: GitHub answered 401 Unauthorized" (or 403, 404) | The poll writes nothing for that issue; the next poll tries again | The triage token expired, was revoked, or lacks a permission (Issues on the alerts repository; Contents and Pull requests on the code repository): make a new one (runbook, step 5) |
| "triage: another poll is running; this one does nothing" | A poll started by hand while launchd's ran, or the other way round | Nothing |
| "triage: -token-file must be a file only you can read (chmod 600)" | The job does not start | `chmod 600` the file, as `ti-triage` |
| A comment saying "The journal slice could not be fetched" | The dashboard could not be reached over the tailnet, so the analysis used the alert issue alone | Check the dashboard (`systemctl status ti-dashboard`) and that the Mac mini is on the tailnet |

## What backs this

- ADR 0019, amendment of 2026-09-24, "Alerting": what alerts, once per
  incident, repeats until acknowledged, the outside heartbeat; its amendment
  of 2026-10-17 (the stale episode, and the sale back to 98%).
- ADR 0027: the durable log both programs read.
- `docs/live-trading/plan.md` section 3 and decision D6 (the sale's steps),
  section 5 (the margin-cushion alarm) and section 7 (the channels).
- Tests in `internal/report`, read from synthetic logs, among them
  `TestEveryRefusalAlertsOnceUrgently`,
  `TestAKillSwitchOrStaleRefusalAlertsOnlyWhenFlagged`,
  `TestAWithheldRunIsOneIncidentAndADecisionEndsIt`,
  `TestAnAllUnaffordableWithholdIsUrgent`, `TestALabelsMissingWithholdIsUrgent`,
  `TestHeartbeatLossIsCountedInSessionsAndAlertsOncePerSilence`,
  `TestEachMarginAlarmLevelChangeIsAlerted`,
  `TestAWithheldSaleTheOwnerMustMakeByHandIsAlertedUrgently`,
  `TestANonPositiveWithheldSalePagesSellByHand`,
  `TestASaleRefusedAsBrokerHoldingPagesSellByHand`,
  `TestAFillTheEngineRefusesCountsNothingTowardTheSale`,
  `TestAChannelTheReporterCannotUseIsAnUrgentAlertOnTheOthers` and
  `TestTheSummaryListsTheDaysSkippedTrades`; for a session's own reading,
  `TestASessionsSummaryShowsItsOwnReading`; for a retired order,
  `TestTheSummaryListsABoostRetirementWithTheIBKRCheck`,
  `TestARetirementOnALaterDayIsListedOnTheDayItIsRecorded`,
  `TestAnOrderIBKRReportedOnAfterItsRetirementIsNeverCalledUnsent`,
  `TestAMomentumRetirementIsCalledUnsentOnlyWithNoVenueReport` and
  `TestARetirementTheEngineRefusesNeverSaysAnOrderWasNotSent`; for the SPY comparison,
  `TestADepositMidSeriesIsNotOutperformance`,
  `TestAWithdrawalMidSeriesIsNotUnderperformance`,
  `TestADividendExDateLiftsTheBenchmarkSide`,
  `TestTheVerdictSaysWhetherTheAccountIsBeatingSPY`,
  `TestTheAssumptionNamesALedgerThatIsAbsentOrUnreadable`,
  `TestAVersion1SeriesSaysDividendsAreNotCounted` and
  `TestATransferIsMirroredAtTheCloseOfItsNewYorkDayOrTheNextSession`.
- Tests in `cmd/reporter`, among them
  `TestAJournalTheReporterCannotReadStillAlertsAndChecksTheHeartbeat`,
  `TestAFailureOnOneChannelIsNeverADeliveryAndOnlyThatChannelIsRetried`,
  `TestAnUnacknowledgedHaltRepeatsOnBothChannelsUntilAcknowledged`,
  `TestAnAlertForInformationIsSentOnceAndListedInTheDailySummary`,
  `TestASituationThatWorsensIsANewAlertSentAtOnceAndRepeated`,
  `TestAFailedSendOfAnAlertForInformationIsTriedAgain`,
  `TestTheDailySummaryNeverGoesThroughThePublicRelayOrToTheIncidentsChannel`,
  `TestTheSecretsFileSuppliesTheChannelSecrets`,
  `TestOneChannelsBadSecretNeverSilencesTheOther`,
  `TestPushoverPostsTheDocumentedFormFieldsAndPagesAtEmergencyPriority`,
  `TestPushoverAnswerThatIsNotAcceptedIsNotADeliveryAndLeaksNothing`,
  `TestAMalformedSecretsLineSetsAsideOnlyWhatItLeavesUnset`,
  `TestTheServiceFileRunsTheReporterOnTheEnginesLog`,
  `TestTheDailySummaryGivesTheVerdictWithTheFlexLedgersTransfersMirrored`,
  `TestAMultipartNtfyMessageHasOneDeadlineForAllItsParts`,
  `TestRestoringTheSummaryRouteResolvesTheNoticesIncident`,
  `TestTheNoChannelNoticeIsKeyedByTheAccountAlone`,
  `TestTheDailySummaryGivesThisMonthsCostsFromTheLedgerBesideTheCashLedger`,
  `TestAReporterThatFailsEveryFiringPagesOnceAndRemindsHourly`,
  `TestAFailureAfterTheUnitWasSeenWellPagesAgain`,
  `TestAFiringThatFindsATradingUnitFailedSendsNoPing` and
  `TestTheTimerMakesTheRepeatAndAcknowledgementBoundsTrue`; in
  `internal/report`, `TestEveryKindNeedsActionUnlessItIsListedForInformation`,
  `TestAPendingCashReadIsForInformationOnlyWhileNothingIsWithheld`,
  `TestTheStateAtReporterStartNamesBoostsStoppedBuys`,
  `TestTheSecondRejectionStopsBuysAtOnceInTheStanding` and
  `TestAnUnreadableDecisionDoesNotSilenceTheStandingAndIsNamedAsPossiblyStopping`.
- Tests in `cmd/dashboard`, among them `TestEveryRouteRefusesEveryWritingMethod`,
  `TestDashboardShowsTheDaysSkippedTrades`,
  `TestDashboardListsABoostRetirementWithTheIBKRCheck`,
  `TestTheDashboardShowsUnreadVenueReportsAndUnacknowledgedOrders`,
  `TestOrderRecordsThatDoNotReadAreSaidAndHideNothing`,
  `TestTheCardShowsAnOpenIncompleteReadEpisode`,
  `TestTheCardSaysNothingOfAClosedEpisodeAndFollowsTheRecordOnEachRequest`,
  `TestTheCardSaysUnknownWhenTheRecordCannotBeTrusted`,
  `TestEachRecordShowsOnlyOnItsOwnAccountsCard`,
  `TestARecordOfAnotherAccountIsNotShownOnTheCard`,
  `TestAStoppedAdaptersRecordIsStillShownOnACardWithNoRun`,
  `TestTheServiceFileReadsEveryAdaptersIncompleteReadRecord`,
  `TestDashboardRefusesAJournalThatDoesNotVerify`,
  `TestListenAddressMustBeLoopbackOrThisHostsTailscaleAddress`,
  `TestTheEquityCardOpensWithTheVerdictInWordsAndColour`,
  `TestTheChartDrawsGrowthSoADepositDoesNotBendIt`,
  `TestTheDashboardReadsTheFlexLedgerForEachEngineDirectory`,
  `TestTheCashLedgerFlagNamesTheAccountItBelongsTo`,
  `TestTheCostsCardSitsUnderTheEquityComparisonWithEveryPeriodAndKind`,
  `TestTheDashboardTotalsTheCostsLedgerBesideEachAccountsCashLedger` and
  `TestTheServiceFileServesTheBoostLogOnTheOnePort`.
- Tests in `cmd/triage`, among them
  `TestAFakeAlertIssueGetsOneAnalysisCommentAndASecondPollAddsNothing`,
  `TestAPollWithNothingNewSpendsNoModelUsage`,
  `TestTheDailyCapSkipsWithOneCommentAndNoModelCall`,
  `TestAResolvedIssueNeverAnalysedIsAnalysed`, `TestTheOffFileStopsTheJob`,
  `TestAnInvocationIsRecordedBeforeTheModelIsCalled`,
  `TestTheStateIsSyncedBeforeTheModelIsCalled`,
  `TestAnInterruptedSessionLeavesTheIssueEligibleOnce`,
  `TestTheDailyCapCountsTheDayOfEachCall`,
  `TestAnIncompleteOrInvalidStateFileStopsTheJob`,
  `TestHandledIssuesAreNeverReadAgain`,
  `TestAClosedAlertsRecordIsDroppedThirtyDaysAfterItWasLastListed`,
  `TestARecordWhoseIssueDisappearsFromListingsIsBounded`,
  `TestAClosedIssueHandledJustBeforeDay30KeepsItsRecordUntilUnlistedFor30Days`,
  `TestAnAlertShiftedPastAPageByARelabelIsAnalysedAtTheNextPoll`,
  `TestFieldsThatGrowUnderRedactionStillFitOneComment`,
  `TestADefectGoesThroughTheGateToADraftPullRequestOnGitHub`,
  `TestAlertsAreListedFromOneRepositoryAndThePROpenedInAnother`,
  `TestTheGateCommitsTheTestFirstRedThenTheFixGreenAndPushesTheBranch`,
  `TestTheRedCheckMustShowTheNewTestFailingByName`,
  `TestTheGateCommandRunsAsItsOwnUserInASandbox`,
  `TestTheSandboxDeniesTheNetwork`, `TestAnUnavailableGateRefuses`,
  `TestALinkTheGatePlantsNeverRedirectsTheJobsWrites`,
  `TestTheGatesCopyIgnoresTheSessionsExportRules`,
  `TestAGateFailureDuringTheSessionsCommandsIsTheGates`,
  `TestAnAlertOpenedBetweenTheTwoListingsIsInTheNext`,
  `TestOnlyGoCodeAndDocsAreOpenedAsAFix`,
  `TestThePrePushCheckReadsFileNamesAndRefusesBinaries`,
  `TestAnOwnerActionIsStatedAndNeverDone`,
  `TestNoSecretAccountIDOrFigureReachesACommentOrPR`,
  `TestClaudeIsHandedTheSliceAndTheIssueWithEveryFigureRemoved`,
  `TestASliceThatDoesNotCoverTheAlertIsSaidSo`,
  `TestTheSliceIsAPlainGETWithNoCredential`,
  `TestTheClaudeSessionIsHeadlessWithItsToolsRestricted` and
  `TestTheSessionRunsInClaudeCodesSandboxWithExactCommands`; in
  `cmd/dashboard`, `TestTheJournalSliceServesTheJournalQueryReportsOfEachCurrentRun`,
  `TestTheJournalSliceCarriesNoFigure`,
  `TestTheJournalSliceTakesAWindowAndSaysWhatEachRunCovers`
  and `TestEveryRouteRefusesEveryWritingMethod`, which covers the slice.
- Tests in `internal/report` for the costs block:
  `TestTotalsPerKindForTheMonthTheYearAndSinceTheStart`,
  `TestACommissionAlreadyOnAFillIsNotCountedTwice`,
  `TestEarlierRunsFillsCountSinceTheStart` and
  `TestCostsAsAShareOfAverageNetLiquidation`.
- `deploy/rehearse.sh`, which installs the programs in a clean Ubuntu
  container and runs the reporter with its unit's own command line.
  In the systemd container, the maintenance drill checks that the failure
  hook succeeds and the reporter refreshes the hold on the same failed
  data job without notifying anyone. After the data job fails, the drill
  gives each query for its result and invocation ID five seconds. A failed
  query stops the drill even if it printed an answer.
  The first firing after the window closes must page ntfy and Pushover
  and open one GitHub issue. The next firing must send nothing, including
  no reminder comment. For both the data job and the engine, the drill
  checks that the original issue stays open with the `alert` label and
  without `alert-resolved`, and that all three channel send times stay
  unchanged. For holds and completed deliveries alike, the drill requires
  a regular file and checks the whole record before any session boundary
  retry. It requires the `keys` array and rejects unknown fields, duplicate
  members, invalid Unicode, nulls and out-of-range repeat counts. It checks every
  send time, bookkeeping time and channel baseline. Each channel send
  time needs a matching delivery key. Bookkeeping times can stand alone.
  Repeat keys need a channel or bookkeeping prefix and an alert separated
  by `|`. The drill rejects a send time or repeat count for a receipt or
  cancellation (see "The delivery rules"). For an engine failure it also
  checks the recorded hold time against New York session hours.
  A capital-safety hold fails the drill even if the clock crossed a
  session boundary while the hook or reporter ran.
