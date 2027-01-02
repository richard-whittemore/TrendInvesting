# The server: what runs where

*For the owner. The Lightsail server: which programs run on it, under which
users, when each starts, where its configuration and secrets live, what is
backed up, what you start by hand, and what can go wrong. The step-by-step
setup is `docs/runbooks/lightsail-deployment.md`; this chapter is what you
need to know to look after it. Paper trading runs here. The Mac mini's
container is only a local rehearsal of this server, set up by the same
provisioner and units: [mac-mini](mac-mini.md) says what differs there.*

## Installing a build

**Deploy order** — From the updated checkout, run
`sudo deploy/release.sh --install` to reinstall `ti-release` before running
the new `sudo deploy/provision.sh services` or `all`. An older `ti-release`
can report a live provisioner's lock as stale, and does not take the kernel
lock below.

`provision.sh services` and `ti-release` share the lock at
`/opt/trend-investing/releases/.lock`. If either is installing programs,
a second install refuses immediately and tells you to check the lock with
`sudo ti-release --status`. Each installer leaves the lock in place if
its `pid` file no longer identifies that installer. If the PID is unknown
or either installer may still be running, leave the lock alone and follow
[Upgrading](../runbooks/lightsail-deployment.md#upgrading-tag-release-ti-release).
When removing the `pid` file and then the lock folder, `ti-release` and its
removal commands ignore HUP, INT and TERM so those signals cannot leave an
empty lock folder.

Both installers also hold an exclusive kernel lock (`flock`) on
`/opt/trend-investing/releases/.install.flock` from before they take the
`.lock` folder until they exit, cleanup included (`provision.sh all` lets
both go together at the end of its services step). The file is never
removed, so every run locks the same file. The kernel lets go of the lock
when the installer and any child process still holding it have ended.
`ti-release` closes it for its window waits, the confirmation program and
the attestation check. Every other child keeps it, downloads included, so a
download left running after its installer was killed keeps the next
installer out until it ends (within its time limit) rather than writing into
that installer's files. A second
installer that finds it held refuses at once, saying `another installer
holds the kernel lock` and naming the folder's `pid` file, even if the folder
was removed by hand. If `flock` itself fails for another reason, the
installer says `cannot take the kernel lock` with flock's exit status.
Without `flock` (util-linux) installed, or if the file is a link or not a
regular file (checked before it is opened, so a FIFO there cannot block the
run), nothing is installed. The `.lock` folder and its `pid` file stay, for
`--status` and the runbook to say who holds it.

Just before each change to an installed file, the installer checks again
that the `pid` file still names it. For `provision.sh services` that is each
program, `BUILD` and the engine backup. For `ti-release` it is also each
release record (`current`, `previous`, `moved`, `installing`, a build's
`.tags`, the engine copy in `.engine-before`; the check comes after the waits
for a maintenance window and an answer, except that one rename: when an
install turns an earlier run's `moved.next` into `moved` just after the
answer, the check is not made, a known gap), each move of a saved build or `.replaced`, the prune, and every
step of putting a build back. If the check fails, either installer stops at
once with `lost the install lock before publishing NAME; NAME unchanged. The
install was taken over, so nothing further was changed`, and exits non-zero.
It puts no build back, removes no marker (`installing`, `.replaced`,
`.engine-before`, a staged `.NAME.new`), and leaves the `.lock` folder to its
new holder. Whatever it had already installed stays installed, so the
programs may be a mix of builds: follow the runbook's Upgrading steps, which
check status and finish the release by hand.

The supervisor runs installs one at a time under this shared lock. Leave
the staged build alone until the install finishes. Services reads helpers
one at a time, but it installs a program only when its private copy is the
file the build's own `checksums.txt` lists (below), so a program another
build replaced part way through the read stops the install, and nothing is
installed. Taking over a stale lock is a manual runbook step, done under the
same kernel lock. A paused installer that resumes after a takeover changes
nothing more: its kernel lock kept any other installer and the takeover
itself out meanwhile, and its `pid` file no longer names it.

Services stops before installing files if a release or rollback is unfinished,
the release pointers are unreadable or inconsistent, or the saved build
fails verification. Check `sudo ti-release --status` and resolve the release
first. A first install requires an empty releases directory apart from the
lock folder and the kernel lock file. Never remove `current` to force a services install.

On a ti-release-managed server, where
`/opt/trend-investing/releases/current` exists, use `ti-release` to install
builds. `bin/BUILD` records the installed engine build; `releases/current`
records the release installed for the other programs. They may differ. The services step skips
every Go program a release carries (`ti-release --programs`: `ti-engine`,
`ti-reporter`, `ti-dashboard`, `operator`, `journal-query`, `universe-rank`,
`ti-gateway-start` and `ti-gateway-heal`) on these servers, except one the
installed release does not carry (a release saved by the six-program
`ti-release` lacks `ti-gateway-heal` and `universe-rank`), which it installs
from the staged build as before. A program counts as carried only when the
release's `checksums.txt` lists it and its file is in the release's folder:
the six-program `ti-release` kept a newer release's whole `checksums.txt` but
only its own six programs. Services asks `ti-release --programs DIR` to
verify the saved directory against its checksums and generation marker
before deciding which programs it lacks. A saved `.tags` must be a regular
file and cannot be a symlink. If the folder holds `.tags` or either
shadow-replay file, `.programs` must say `eight`. The hand-installed snapshot
(`initial`) may lack programs, but it must never contain `.tags`,
`shadow-replay.txt` or `shadow-replay.sha256`. Any one of them stops verification.
Services never installs a program of the engine class
(`ti-release --programs` prints each program's class), whatever its name, and
refuses a class it does not know. It still provisions
units, libexec scripts, settings and configuration stubs. The data step is
installed as usual.

For a server installed through services, copy the built programs to the
server, then run
`sudo env TI_DIST=/path/to/build deploy/provision.sh services` from the checkout.
The services step installs all eight programs from `deploy/build-engine.sh`,
including `ti-engine`. `operator` goes in only beside the engine build it
came with, the rule `ti-release` follows: its build stamp must be the staged
engine's own stamp and the staged `BUILD`. For a build whose `checksums.txt`
lists no `ti-engine` (the Mac mini's container rehearsal trims one to be so),
it must be the installed engine's stamp and `bin/BUILD` instead. A newer `operator` could write a fresh-run approval the
installed engine cannot read. Otherwise the installed `operator` is left as it
is and the log says so, naming both builds; the other programs still go in.
On a server with no release, services installs only a whole build: every
build `deploy/build-engine.sh` makes lists all eight programs in its
`checksums.txt`, so a build directory with `ti-engine` or a helper taken out
is a copy cut short and is refused. Copy the whole `dist/`.

Finish copying the build before running services. Under the lock, services
copies `BUILD` and `checksums.txt` first, calculates the selected files'
SHA-256 checksums in memory and verifies the private copies against them. It
also compares the copies with the source files, checking `BUILD` and
`checksums.txt` last. Then the private copies must be the one build the
copied `checksums.txt` describes: the manifest `deploy/build-engine.sh`
writes of the eight programs it built and of the `BUILD` beside them, just
before `BUILD`. The private `BUILD` and every selected Go program in the
build directory must match its one line there, and every selected program
the manifest lists must be in the build directory. Comparing the build
directory with the private copy cannot see a helper replaced with another
build's before the first checksum pass reached it, or a copy of the build
cut short; the manifest can. A build directory with no `checksums.txt`, one
that does not list `BUILD` or a staged selected program exactly once, a
`BUILD` or program that does not match it, or a selected program it lists
that is missing from the build directory (even when no selected program
arrived at all), stops the install with nothing installed: copy the whole build directory again, or rebuild it. A difference
or failed read stops the install too. All later checks and installs use the
private copy.

**A build made before the manifest is refused.** `deploy/build-engine.sh`
wrote no `checksums.txt` before this check was added, and copying such a
build again changes nothing. Whenever services would install a Go program
from the build directory (on a server with no release, or whose installed
release does not carry every program, "Installing a release"), a build
directory holding any such older Go program stops every services run with
`no checksums.txt`, nothing installed: the unit files, settings, the
Gateway files and `ti-data` are not installed either, so the data step
("The data step" in the runbook) and a helpers-only install stop too.
Before the next services run, rebuild `dist/` with the current
`deploy/build-engine.sh` (from a clean checkout whose `deploy/build-engine.sh` writes `checksums.txt`)
and copy the whole folder again, or, to install only `ti-data` or the unit
files, take the older Go programs and `BUILD` out of the build directory first.

Services installs `operator` only after `ti-engine` and checks the installed
engine and `BUILD` again before publishing `operator`. It stages each helper,
`operator` and `ti-data` beside its destination at the reserved name
`.<program>.services`, compares every byte with the private copy, syncs the
file, renames it into place and syncs the directory. An interrupted copy
leaves the old executable intact. The next attempt to install that program
reuses the reserved path. If a step fails, programs already renamed stay in
place. Check the log before retrying.

By default `ti-data` comes from the same build directory.
`TI_DATA_BUILD` can select a different data-job file. With `TI_DIST` unset,
the build directory defaults to `dist/` beside `deploy/`.

When services copies programs from the build directory (on a server with no
release, or whose installed release does not carry every program, "Installing
a release"), and it selects any staged Go program, or the build
directory holds `BUILD` or `checksums.txt`, the build directory must contain a
valid `BUILD` and the build's `checksums.txt`, and every selected program that
manifest lists. On a server whose release carries every program, services
reads neither file. A data-only install copies `ti-data` alone (or names it with
`TI_DATA_BUILD`): no `BUILD`, no `checksums.txt` and no Go program.
`deploy/build-engine.sh` writes the build stamp of a clean, committed tree
there. A dirty tree is refused, by `scripts/build-stamp.sh --require-clean`,
which `deploy/build-data.sh` uses too. `TI_ALLOW_DIRTY=1` is for local experiments
only and must never be used for a server build. A tree git cannot describe
(not a git checkout, or a broken one) is refused too, and `TI_ALLOW_DIRTY=1`
does not change that. The identity must be one
non-empty ASCII line, contain only letters, digits, dots, underscores or
hyphens, and be at most 64 characters, with an optional final newline.
The services step checks this and any installed `bin/BUILD`. Before installing
any files, it requires the staged engine to carry exactly one distinct
`buildinfo.Version` stamp whose value equals `BUILD`. The linker can record
the same value twice. The symbol must start a line or follow a byte other
than an ASCII letter, digit or underscore, as in `/internal/buildinfo.Version=`.
Every value must end at a NUL, space, tab, carriage return, newline, single
or double quote, or backtick. End of file does not count. Even beside a
valid stamp, `otherbuildinfo.Version=new-build`, `new-build+other` as a
value, or a missing delimiter makes the build malformed.
`ti-release` reads stamps the same way. On refusal, services names the
mismatched value or reports `none`, `more than one distinct stamp` or
`malformed`. If it cannot complete the check, it reports `check failed`.

A selected program missing from a data-only install (no
`BUILD`, no `checksums.txt`) leaves an installed copy in place; one a build's
`checksums.txt` lists but that is missing stops the install (above). With no copy installed,
the engine and the Gateway healer are skipped and any other unit that needs
its program fails.

If the staged engine has exactly the same bytes as the installed engine,
the services step leaves the engine in place, updates `bin/BUILD` through a
temporary file and logs `ti-engine already at <build>`.

For a changed engine, both the engine and `BUILD` are copied to temporary
names in `/opt/trend-investing/bin/` before making a backup. The engine is
then renamed into place, followed by `BUILD`. A running engine keeps its open
binary and picks up the installed binary at its next fresh run. Before
any writes, and again before replacing a changed engine, the services step
refuses while any engine unit is activating, deactivating or reloading, or if
systemd cannot answer the query. An active engine can keep running.

The backup is named `ti-engine.<old BUILD>.bak`, or `ti-engine.bak` when
there is no installed `BUILD`. An existing backup with the same bytes can
be reused. If its bytes differ, the new backup gets a UTC timestamp, such as
`ti-engine.<old BUILD>.20261115T120000Z.bak`. Backups are never overwritten.
If that timestamped name also holds different bytes, installation stops
before replacing the engine. The services step logs the old and new build
identities and the backup name after installation. Before replacing the engine,
it syncs the backup file and its directory with GNU coreutils `sync`. After
renaming the engine and BUILD into place, it syncs the directory again. A
failed sync stops installation.

## What it is and why

One virtual machine at AWS Lightsail: Ubuntu 24.04 LTS, x86_64 (IBKR ships
IB Gateway for Linux x64 only), US East (Ohio), the 4 GB plan: $24 a month,
2 vCPUs and an 80 GB SSD (plan sections 3 and 8). It was the 2 GB plan until
2026-12-10, when you moved it ("Moving the server to a bigger plan", below). Everything that trades runs on it: a joint IB Gateway for Boost and a separate paper Gateway for the
Traditional IRA, the market-data step, one engine and one IBKR adapter per account
(the Roth remains on hold), the reporter and the dashboard. It is reachable only over
Tailscale, your private network: the firewall refuses everything else. The
Gateway's API port (4002 for the joint paper login, 4003 for the Traditional IRA's, 4001 for live) is for programs on the
server itself, the engines and adapters, and the Gateway refuses every other
client: the rendered IBC settings reject incoming connections from any address
but the server's own and trust none. Two more layers drop outside connections
to ports 4001–4004: the server's own port guard, which Tailscale's rules cannot
override ("The server's own guard on the Gateway's ports", below), and the
firewall's denies, which they can.

On a server set up earlier, apply all of this from the checkout, in this order:

1. `git pull`.
2. `sudo deploy/provision.sh services`. It installs the changed
   `render-ibc-config.sh` into `/usr/local/libexec/trend-investing`, the port
   guard and the units. On a server with no release installed, first copy a
   fresh build including `BUILD` into `dist/` (or name another build directory
   with `sudo env TI_DIST=/path/to/build deploy/provision.sh services`): it
   installs those programs too, `ti-engine` included (`operator` only beside
   the engine build it came with; otherwise the log says it was left), and a
   running engine picks up the new binary at its next fresh run. Where `ti-release` manages
   the programs, it leaves them alone ("Installing a build", above).
3. `sudo deploy/provision.sh gateway` (repairs `/opt/ibc` modes).
4. `sudo deploy/provision.sh twsapi` (rebuilds the adapter environment with
   open modes).
5. `sudo deploy/provision.sh firewall`.
6. `sudo systemctl restart ti-gateway`, and `sudo systemctl restart
   ti-gateway@trad-ira` if that one runs (each logs in again; a phone prompt
   may come).

`services` keeps every engine `.env` and `.config` already in
`/etc/trend-investing/engines/` (see the caution under the file table). Then
check, as the owner: the Gateway log shows `Login has completed`, and `sudo
grep -E '^(AcceptIncomingConnectionAction|TrustedTwsApiClientIPs)='
/run/ti-gateway/config.ini` prints `AcceptIncomingConnectionAction=reject` and
`TrustedTwsApiClientIPs=` (an empty list); for the IRA's Gateway the file is
`/run/ti-gateway-trad-ira/config.ini`.

The guards are: the IBC files' modes; those two settings; the port guard; the
Gateway's read-only API, which holds in dry-run only, since paper sending needs
it off; the firewall's denies; and Tailscale's access rules, a separate owner
step to take before you turn read-only off ("Closing the Gateway's ports to
your other devices", below). Each `provision.sh` step is safe to repeat.
Everything that sets it up is in `deploy/`, run by `deploy/provision.sh`.

One machine keeps the cost at about $288 a year, plus its snapshots (plan
section 8). The price
is that a reporter on the same machine cannot notice the machine itself
dying: that needs an outside watcher, a Healthchecks check that pages you
when the reporter's pings stop ("The outside heartbeat", below).

**Memory.** On Lightsail only, `sudo deploy/provision.sh services` caps the
installed Gateway's heap at 512 MB (`-Xmx512m`). It refuses, changing
nothing, a file with other than exactly one `-Xmx` line, with another
heap-sizing option (`-XX:MaxHeapSize`, `-XX:InitialHeapSize`,
`-XX:MinHeapSize`, `-XX:MaxRAM...`), or with an initial heap (`-Xms`) above
512 MB or not written in `m` or `g`. The cap applies at the Gateway's next
start; provisioning never restarts it. The same cap applies to the Traditional
IRA Gateway. Provisioning installs that instance disabled; the owner starts it.
The server deliberately has no swap: `ti-secrets` and `ti-unlock` refuse
while any swap is on ([ADR 0028](../adr/0028-server-secrets-rest-encrypted-and-are-unlocked-into-memory.md), no plain
text on the disk). Memory pressure is met by the heap cap and the memory
sampler. The 2 GB plan proved too small even so, and the server was
upgraded to 4 GB on 2026-12-10 ("Memory", below).

## Users

| User | Runs | Can see |
| --- | --- | --- |
| `ti-gateway` | IB Gateway and IBC | the IBKR login, handed to it alone |
| `ti-ntfy` | your own ntfy server (below) | its own cache folder, `/var/lib/ntfy`, and nothing else |
| `ti-trader` | the data step, the Flex readers, the engines, the adapters, the reporter, the failed-unit page, the dashboard, the memory sampler, the CPU steal check, and the `operator` and `journal-query` tools when you run them | the market data, the engines' logs; a private view of the secrets file holding only the keys it reads (the data step, the Flex readers, the reporter, the failed-unit page; "Where the secrets live", below) or a private copy of its own account's file (the adapters, the Flex readers), each handed only to the units that need it; never the IBKR login |
| `ti-operator` | nothing by itself: you run the `operator` tool as it to record an instruction ("Reading the logs and the kill switch on the server", below) | the engines' folders, through its group `ti-trader`; it owns each account's operator inbox |

The port guard, the Gateway healer and the network watchdog run as `root`.
The four users above are system users
with no login shell. You log in as `ubuntu` and use
`sudo`.

## The units and timers

Times below are New York time unless marked UTC (the memory timer uses UTC).

| Unit | What it does | When it runs | Today |
| --- | --- | --- | --- |
| `ti-gateway.service` | The joint login's IB Gateway under IBC, logged in to IBKR; Boost uses it | Enabled, but at boot systemd refuses to start it until the secrets are unlocked; `sudo ti-unlock` then starts it. systemd retries after 30 seconds if IBC exits (for example when the weekly phone approval times out) or staging in `ExecStartPre` refuses a missing, empty or wrong-mode login file, a missing `=` or an unknown key. It stops on exit 64, 65, 77 or 78 from `ExecStart`, including renderer errors (64, 65 or 78), and with exit 77 after 3 login attempts of any kind within 24 hours ("The Gateway is logged out"). IBC restarts the Gateway nightly at 11:45 PM and logs in again from cold every Sunday at 09:00 (`/etc/trend-investing/gateway.env`). systemd allows three starts in ten minutes; a fourth leaves it failed | Boost is on IBKR paper trading through it |
| `ti-gateway@trad-ira.service` | The Traditional IRA's own IB Gateway, on port 4003 ("The Traditional IRA's Gateway", below) | You start it, after every boot too: `ti-unlock` does not. Once running it restarts as the joint one does, nightly at 11:55 PM and from cold on Sunday at 09:20 | Installed by `provision.sh services`, which does not enable it: `systemctl is-enabled ti-gateway@trad-ira` says whether yours is. The Traditional IRA is on IBKR paper trading through it |
| `ti-gateway-guard.service` | Loads the rule that lets only the server itself reach ports 4001–4004 ("The server's own guard on the Gateway's ports", below) | At boot (enabled); both Gateways need it | Installed and started by `provision.sh services` |
| `ti-gateway-heal@.service` | Root-owned, bounded Gateway link recovery | Adapter OnFailure hook; once per incident, no more than once in two hours; waits for the same unattended login as nightly and Sunday restarts, then starts only its own adapter; if IBKR ever requires phone approval, login times out and the existing page stands | Install with the owner's yes; see Gateway healer below |
| `ti-data.timer` and `ti-data.service` | The daily data job: records the day's market data from Massive and writes the Boost engine's input ([market data](market-data.md), "The daily data job") | Monday to Friday at 06:05, 07:05 and 08:05, for the previous session: Massive's free plan serves a session's prices only the next morning, and the adapter's morning reading stands for the session's close only with the Flex reader's executions proof, else the session is withheld ([market data](market-data.md), "The free plan's timing"; [reconciliation](reconciliation.md), "The executions proof"). A 403 at the first two firings is a quiet wait; one that persists at 08:05 fails the unit and pages you ("The free plan's timing" in [market data](market-data.md)). A firing missed while the server was off runs when it starts again. A run is stopped after an hour | Built and installed by `provision.sh services` when `dist/ti-data` is beside `deploy/`. Until the Boost engine has been started once (no `run.env` and no run log in its folder) a firing waits quietly and succeeds; it refuses, and the unit fails, for a real fault, including a `run.env` lost after a run (a run log or a run stream folder is the sign) ("The reporter before the first run", below) |
| `ti-data@trad-ira.timer` and `ti-data@roth-ira.timer`, with `ti-data@<account>.service` | The same daily data job for each IRA: writes that account's momentum input | Monday to Friday: Traditional IRA 06:15, 07:15 and 08:15; Roth IRA 06:30, 07:30 and 08:30 | Installed and enabled by `provision.sh services`; each waits quietly until its account's engine has been started once |
| `ti-flex@<account>.timer` and `ti-flex@<account>.service` | The Flex reader: each account's deposits, withdrawals and costs from IBKR, and the executions proof the morning delivery needs ([reconciliation](reconciliation.md)) | Monday to Friday: Boost 05:30, 06:30 and 07:30; Traditional IRA 05:45, 06:45 and 07:45; Roth IRA 06:00, 07:00 and 08:00. A run is stopped after 90 minutes | Installed but **not enabled** by `provision.sh services`: you enable each account's timer once its Flex token, query IDs and account number are filled in and its engine has run |
| `ti-engine@boost.service` (and `@trad-ira`, `@roth-ira`) | One engine per account ([engine](engine.md)); it waits for no Gateway, and starting it starts none: each account's adapter waits for its own | **Never by itself.** Not started at boot, never restarted by systemd (`Restart=no`): every start is yours ([restart](restart.md)) | Boost on IBKR paper trading since 2026-11-20; `@trad-ira` on paper trading since 2026-11-30 ([momentum](momentum.md)); `@roth-ira` has its configuration and starts in dry-run once you name its account and birth month |
| `ti-reporter@boost.timer` and `ti-reporter@boost.service` | The reporter: alerts and the daily summary ([alerts and dashboard](alerts-and-dashboard.md)). One instance per account; Boost's and both IRA reporter timers are enabled | **Every 5 minutes, around the clock, seven days a week**, so an alert reaches you within 5 minutes, overnight and at weekends too. A firing missed while the server was down runs at boot. A run is stopped after 4 minutes | Built and installed by `provision.sh services`. It reads the log named by the Boost engine's `run.env` at every firing, until the engine has been started once it logs that it is waiting for the account's first run, skips only the reading of the log, and otherwise runs as usual ("The reporter before the first run", below); it fails, with a message, until the `secrets.env` entries below are filled in |
| `ti-memory.timer` | Triggers the memory sampler ([Measuring the server](#measuring-the-server)) | Every five minutes in UTC; the sampler appends only within the selected week | Installed; the owner enables it for the measurement week |
| `ti-memory.service` | Records server total memory, unit counters and installed schedules | On each memory timer firing or a manual start; stopped after two minutes | Requires `memory.env`; failed samples page once and a good run resolves the episode |
| `ti-cpu-steal.timer` and `ti-cpu-steal.service` | Reads CPU steal and fails, so pages once, while it stays high ([CPU steal](#cpu-steal)) | Every five minutes, every week | Built, not yet installed on the server. `provision.sh services` installs and enables it |
| `ti-network-watchdog.timer` and `ti-network-watchdog.service` | Restarts networking, never the machine, when the primary interface has failed or lost its address, and pages once it is back ([The network watchdog](#the-network-watchdog)) | Every minute, from three minutes after boot | Built, not yet installed on the server. `provision.sh services` installs and enables it |
| `ti-unit-failed@.service` | The page that a unit failed: the engine, the adapter, the reporter, the Gateways, the data jobs, the Flex readers, the memory sampler, the CPU steal check, the network watchdog and the Gateway port guard each name it in `OnFailure=`, so systemd starts one instance, named after the failed unit (for the engine, `ti-unit-failed@ti-engine@boost.service.service`), the moment that unit fails. It sends one urgent alert through the reporter's channels (to your phone only near a session: "A failed unit", below) naming the unit, the failed run's last journal line and the manual row to read ("A failed unit", below) | Only when one of those units fails; never by itself otherwise | Installed by `provision.sh services` with the other units |
| `ti-dashboard.service` | The read-only dashboard, on loopback port 8088 | Starts at boot (enabled) | Built and installed by `provision.sh services`; it finds the Boost engine's current run, the newest link of its chain of runs, on every request and follows the chain of runs back to the first, so a restart or an upgrade of the engine needs no dashboard restart. It shows a message, not a figure, until the engine has run once. Install order when a release adds a flag to its unit (the skipped-dividends and incomplete-read flags): release the dashboard build first, then install the unit with `provision.sh services`; an older binary refuses an unknown flag and the unit fails, and so does a rollback to a build from before the flag while the new unit is installed (roll the unit back with it) |
| `ti-ntfy.service` | Your own ntfy server: the only place the daily summary goes ("Your own ntfy server", below). Listens on the server's Tailscale address, port 2586, and nowhere else | Starts at boot once `provision.sh ntfy` has enabled it; tried again every 10 seconds if the Tailscale address is not up yet | Installed by `provision.sh ntfy`, which you run after joining Tailscale. Not part of `provision.sh all` |
| `tailscaled` | Tailscale | At boot | Installed by `provision.sh base` |

`ti-adapter-boost.service` carries the IBKR adapter ([IBKR adapter](ibkr-adapter.md)): never started at boot and keeps `Restart=no`; you start it after the engine, with the bounded exit-3 Gateway healer below as the only automatic recovery exception ([paper trading](paper-trading.md), "Starting the adapter"). It reads the same `run.env` as the engine, reads the engine's log, talks to the engine over its socket, and delivers the data job's stream for the run, so it refuses to start without the engine's log or that run's stream folder, which the data job's warm-up writes ([market data](market-data.md), "The one-time warm-up"). It is skipped, not failed, until `provision.sh twsapi` and `provision.sh adapter` have installed `ibapi` and the adapter's code, and `provision.sh services` has created its configuration (`/etc/trend-investing/adapters/boost.json`, created once and never overwritten, in dry-run with paper sending off). Its reason for stopping is in `journalctl -u ti-adapter-boost`. Each IRA's adapter is an instance of the template `ti-adapter@.service` (`ti-adapter@trad-ira`, client ID 12, configuration `/etc/trend-investing/adapters/trad-ira.json`, created once in dry-run with paper sending off), with the same rules: never started at boot, started by you after its engine and its warm-up except for that same bounded healer; skipped until the same installs and its configuration exist; the template refuses to run as `ti-adapter@boost` ([IBKR adapter](ibkr-adapter.md), "The IRAs' adapter").

Updates: `unattended-upgrades` applies security updates only and never
reboots by itself, because a reboot logs the Gateway out.

## Upgrading the programs

The server has no Go and does not update itself. To put a fix on it, merge it: a merge that changes a release program is tagged for you ("Tagging a release" below), or you can still tag a merged commit on your Mac (`git tag -a v1.2.3 -m "v1.2.3"` and push the tag); either way GitHub builds the server's eight Go programs and publishes them as a tagged GitHub release with their checksums and a build attestation. Then, on the server over Tailscale, run `sudo ti-release v1.2.3`. It downloads that release, checks it, keeps the build now installed as the previous one, installs every program except the engine and `operator` while leaving the engine binary and its build identity untouched (`operator` stays with the engine, below), restarts the dashboard and prints what changed. If the dashboard does not come back, it tries to restore the previous build and tells you how that went (see “If a release fails part way” below).

**Tagging a release.** After every merge to main, `.github/workflows/release-tag.yml` decides whether the merge needs a release, with `scripts/release-tag/next_tag.py`. It does when the merge changed `go.mod`, `go.sum` or any file in a Go package one of the programs `ti-release --programs` lists is built from (the program's own package under `cmd/` or any package of this repository it imports), other than a `_test.go` file, or any file such a package compiles in with `//go:embed`, in a subdirectory too (a `//go:embed templates` takes every file under `templates/`; a file is matched against the embed patterns by its path, so deleting one counts as well). The workflow matches each changed path exactly as Git stores it, including names with non-ASCII characters or embedded newlines. A merge that changes what the release's shadow replay reads also gets a tag: a file under `cmd/engine/testdata/shadow-replay/` (the committed synthetic logs and their declarations, `expected.json`), `scripts/shadow-replay/engine-program.sh`, `scripts/shadow-replay/replay-committed-logs.sh`, `scripts/shadow-replay/verdict.py` or `scripts/shadow-replay/write-release-result.sh`, so a merge that only declares a difference clears a failed replay with a release of its own ([shadow replay](shadow-replay.md), "In the release and nightly on main"). A merge that changes only docs, other tests, Python outside the release replay, or other scripts gets no tag. The change is read from the commit of the highest version tag in the merge's history to the merge, not just from the previous main, so a merge whose own run was cancelled (a waiting run is dropped when a newer merge arrives), failed or never started is still released by the next run, whatever that merge changed; when no version tag is in the merge's own history there is no change to read, and the merge is tagged whatever it changed, so a dropped first release is not lost to a later docs merge. The new tag is the next patch after the highest `vMAJOR.MINOR.PATCH` tag (`v0.1.5` after `v0.1.4`; `v0.1.0` if there is none); tags in any other form (`v1.2`, `v1.2.3-rc1`, `v01.2.3`) are ignored when finding the highest. The tag is annotated and made by the workflow's own token. The release-tag ruleset lets anyone with write access to the repository, this workflow included, create a new `v*` tag, and lets no one but the owner move or delete one (`docs/runbooks/lightsail-deployment.md`, "Upgrading: tag, release, `ti-release`", step 0); `ti-release` refuses a tag whose commit is not on main. The workflow does not trust a tag it did not check: if any `vMAJOR.MINOR.PATCH` tag is a lightweight tag or is on a commit that is not on main (one made by mistake with a write-access token), the run fails, naming the tag and saying the owner must delete it, rather than using it (a `v9.0.0` on a branch commit would make every later tag `v9.0.x`) or skipping it (a lightweight tag on a merge would make that merge look already tagged, the release workflow would refuse it, and the merge would go unreleased behind a green run). Every later run fails the same way until the tag is gone, so nothing is tagged meanwhile. Such a tag never has a release. What you do: delete it, which only you can (`git push origin :refs/tags/<tag>`), then re-run the newest failed "Release tag" run; it covers every merge since the last version tag. Tags in other forms are ignored here too. A tag pushed by that token starts no other workflow, so the same workflow then starts the release workflow on the tag (`gh workflow run release.yml --ref` the tag). It is started, not called as a reusable workflow, because `ti-release` requires the build attestation's source ref to be the tag, and a called workflow records the calling run's ref (main) instead; a started release run refuses any ref that is not a `v*` tag. Before it builds anything, the release run checks its tag with `scripts/release-tag/check-release-tag.sh`. It reads the tag from GitHub again, because the workflow's checkout step replaces its local copy of the tag with the bare commit (which made every annotated tag look lightweight, so every release run failed before this check read the tag again). It then refuses a tag it cannot read, a lightweight tag, a tag that no longer names the commit the run started on (it was moved meanwhile), and a tag whose commit is not on main. A release run uses the workflow and scripts of its own tag, so a fix to either helps only tags made after it is merged: re-running an older tag fails as before. Changes to `deploy/build-engine.sh`, `deploy/release.sh` (which holds the program list) or the `Makefile` alone do not tag, although they shape the release; tag by hand if one needs releasing, and only a commit newer than the newest version tag (a descendant of the highest `vMAJOR.MINOR.PATCH` tag's commit, not that commit itself): a hand tag on an older commit would give older code the highest version, and the next docs-only merge would be released again (`docs/runbooks/lightsail-deployment.md`, "The tag"). Tags are only ever created, never moved or deleted. Re-running the workflow is safe. A commit that a version tag already carries gets no new tag, whether the tag is on the commit itself or on a later merge (so a late run for an older merge never gives it a version above a newer release's), and a tag that already exists is refused by git and by the tag ruleset rather than replaced. Re-running is also how a tag with no release is recovered: if a run pushed the tag but did not start the release (the push's connection dropped, or starting the release failed), re-run that run ("Re-run all jobs"). It finds the commit already tagged, checks that the tag has no GitHub release and no release run queued, running or succeeded, and only then starts the release on the tag; if the tag has a release, or one is on its way, it starts nothing, so a tag is never released twice. A release run that failed does not count, so re-running starts a fresh one. Every merge that needs no tag makes the same check on the highest version tag in its history, so a release that failed is started again by the next merge's run without you doing anything. A failed release opens an issue ("When a release fails" below). Each job stops after a few minutes (10 for the tag, 5 for starting the release) rather than holding the one-run-at-a-time queue. A merge that is tagged only publishes the release; nothing installs it, so you still run `sudo ti-release <tag>` on the server.

**When a release fails.** If the "Release" run on a tag ends in anything but success (a failed step, the run's 30-minute limit, or a cancelled run), it opens an issue in this public repository titled "Release run failed", naming the tag, the result and the run; while that issue is open, every later failure adds a comment to it instead of opening another. GitHub notifies you of it as it does of any issue here; it does not page, and it is not in the private alerts repository, which the workflow has no credential for (the weekly mutation run's issue takes the same route). In the repository's Actions tab the "Release" run on the tag is red (or grey if it was cancelled, and perhaps if it hit its time limit), while the "Release tag" run that started it is green (it only starts the build and does not wait for it), and `sudo ti-release <tag>` on the server says the tag has no release; nothing is installed. What you do: open the "Release" run and read which step failed. If it was a passing fault (a download or GitHub error), choose "Re-run all jobs" on it, or just wait for the next merge. If the build itself is broken, re-running fails the same way (and each docs merge starts one more red run): merge a fix, which gets the next tag and its own release ("Tagging a release" above names the files whose change alone you tag by hand). If the failed step is "Shadow-replay the engine it built", the replay hung, its result could not be written, or the program list does not have `ti-engine` exactly once with the class `engine` (the step's log says which; a wrong list needs a merged fix, not a re-run, and then a tag made by hand if nothing else in the merge tags it: see "Tagging a release"): a replay that says FAIL does not fail the run, it blocks only the engine (below). Close the issue once a later release is published; nothing closes it for you. Releases run one at a time for each tag, and a newer run never cancels one in progress; runs on two tags can overlap, since they share no tag and no release. No issue is opened when GitHub never starts the run or its alert job, when a waiting run is cancelled (a newer run on the same tag takes its place), or for a tag made before this alert was merged; a failed "Release tag" run opens none either, and shows only as a red run in the Actions tab.

**Installing a release** is quiet by design. Once the release is fetched and checked, `ti-release` opens a maintenance window sized to its own worst case (the wait below plus 5 minutes, never more than about 7), waits until it is 1 to 3 minutes past a 5-minute mark on the clock (the reporter fires at the marks, up to a minute late, and a firing can run for minutes, so no time is certain to be clear of one; it asks the time, divides the seconds since the epoch by 300 and waits for the 60th second of the next 5-minute cycle if it is not already between the 60th and the 239th, which makes a collision unlikely, and the window makes one harmless), installs the programs, restarts the dashboard, checks that it stays up, and closes the window as it exits, whether the release worked or not, giving the close at most `TI_RELEASE_CLOSE_WAIT` seconds (default 25), or 5 seconds more if the close ignores the stop. If you have already opened a window by hand (`ti-maintenance start`), `ti-release` uses it as it is: it neither replaces, extends nor ends it, and says so. While the window is open an operational unit failure the install causes is recorded and not paged and does not stop the heartbeat; an engine, adapter or Gateway service that fails while a session is near is capital-safety, is never held, pages at once and stops the heartbeat, and every other capital-safety alert still pages ([alerts and dashboard](alerts-and-dashboard.md), "Maintenance windows"). If verification fails after the swap, the installer tries to restore the previous build and closes its window even if recovery fails, so a service the reporter monitors that is still broken pages at its next firing, at most 5 minutes later. The dashboard is not one of them and nothing pages for it: after a recovery that ends `could NOT be put back` (the dashboard is not restarted then), or one that ends `recovery is unfinished` and lists `the dashboard could not be confirmed active`, check it yourself with `journalctl -u ti-dashboard` (“If a release fails part way”, below). You will see "ti-release: waiting N seconds for a quiet moment after a 5-minute mark" and the window's end time in its output; the dashboard says "Maintenance until ..." meanwhile. `ti-release` needs `ti-maintenance` beside it: `sudo deploy/release.sh --install` puts both in `/usr/local/sbin`, and a `ti-release` older than this change must be installed again that way once before its next run; without `ti-maintenance` it installs nothing and says so. The marker is `/run/ti-maintenance/maintenance.json`, in a folder that only root can write: the reporter, the failed-unit hook and the dashboard only read it, so none of them can be made to follow a path that another user swapped, and no unit file or permission changes. It is on `/run`, so a reboot ends any window. It has one fixed layout that `ti-maintenance` writes and the reporter and `ti-maintenance status` both insist on; a file in any other layout (a typo, a damaged copy) counts as no window, and the reporter says so once in its output, never as a page. Each window has an id that `ti-maintenance start` prints; `ti-release` ends only the window with the id it opened (`ti-maintenance end --id <id>`), and only when it can confirm the marker: no marker, or no marker folder, means there is nothing to close, but a symlink, folder, FIFO or anything else that is not a regular file at the marker's path, or a lookup that fails for any other reason, makes `end --id` refuse with "could not look up ... to close window", exit 1 and leave the path as it is, and `ti-release` then logs "ALERT: the maintenance window could not be closed" (the window still ends by itself at its expiry); and just before it replaces anything it needs at least 120 seconds of window left: if there is less (a window you opened, or its own), it waits for that one to end and then opens one of its own for 300 seconds, so it never installs with none and never has two. `ti-maintenance start` refuses while a window is open (`start --replace` replaces it), and every `ti-maintenance` command takes a lock (`flock`, which the server has; the command refuses without it), waiting at most 10 seconds and then failing with "maintenance lock busy", so a start that arrives while another command is closing a window is not undone by it and a stalled command never blocks `ti-release` for ever. A window's length counts from when the lock was got. If `start` is refused because someone opened a window meanwhile, `ti-release` looks at how much of it is left and waits it out or opens its own, up to four times, and refuses to install if none holds; it checks that no engine unit is restarting again after any wait, right before the swap. To cut a window short, `sudo ti-maintenance end`; `ti-maintenance status` says whether one is open, judging the marker as the reporter does.

**`operator` stays on the engine's build.** `operator` writes the fresh-run approval that the engine reads. A newer `operator` can write an approval an older engine cannot read, and a recovery fresh run would then fail. So without `--engine`, `ti-release` leaves `operator` as it is and says what it can show about it (the table below), for example `operator was held back on the engine's build (<build>), not <tag>'s`. With `--engine`, the engine and `operator` move together. A rollback follows the same rule: `--rollback` leaves both, `--engine --rollback` moves both. `ti-release` takes a build's engine to be the installed one only when `bin/BUILD` is valid, names that build, and the two `ti-engine` files are byte for byte the same. Then a release's `operator` is the right one, and it is installed even without `--engine`. The hand-installed build (`initial`) is only a copy of what was there, so its `operator` is installed only when the build stamps inside it and the engine are the same and match `BUILD`. If the identity is missing, invalid or different, `operator` is held back. A server with no engine gets no `operator` until `--engine` installs both. `ti-release --status` has an `operator:` line:

| `operator:` says | What it means | What to do |
| --- | --- | --- |
| `<build>, in step with the engine` | `operator` matches the engine, and the current build is theirs, or is the hand-installed one (`initial`), or no release is installed over them. With `initial`, or no release over them, this can rest on the build stamps alone, as in the next row | before you approve a fresh run, check the installed `operator`'s SHA-256 (below): this line does not say whether the bytes were compared |
| `held back on the engine's build (<build>), not <tag>'s` | `operator` is from the engine's build: a kept build proves it byte for byte, or, when no kept build has the engine, the build stamps inside both programs and `BUILD` are all the same. In that second case only the stamps are compared, not the bytes, so an `operator` of the right build with altered bytes would read the same | being held back is expected, not a fault, but before you approve a fresh run, check the installed `operator`'s SHA-256 (below): this line does not say which of the two cases it is |
| `installed by hand beside the engine (<build>), UNPROVED: ...`, or the same after `held back, not <tag>'s:` | both were there before the first release. `ti-release` copied them as they were, and their build stamps do not show one build | compare the two (below) before you approve a fresh run |
| `WARNING: UNPROVED: could not verify the operator source for the engine (<build>)` | The check of the kept builds failed. Matching stamps alone cannot prove that the installed bytes are right. | Check the build files, checksums and permissions, then repeat `ti-release --status` and compare the two programs below before approval. |
| `WARNING: UNPROVED: no kept build holds this operator with the engine (<build>)` | `ti-release` cannot tell whether they match. No kept build proves it, and the build stamps are missing, unreadable or different. It can mean that `BUILD` is not valid, that someone copied `operator` by hand, or that a failed `--engine` install left a newer `operator` | compare the two (below) before you approve a fresh run |
| `WARNING: an --engine install did not finish (or is running now), ...` | an unfinished install may have replaced an engine file, or the installer cannot check the unfinished-install mark. The `engine:` line may be wrong too | do not approve a fresh run. See "If a release fails part way" below |
| `WARNING: <tag>'s, but the engine is <build>` | an older `ti-release` or a hand copy put another build's `operator` beside the engine | do not approve a fresh run with it. Run `sudo ti-release <the current tag>` again: it puts the right one back if a kept build is shown to have it. Otherwise put the engine's own `operator` there by hand (below) |
| `no operator is installed` | there is none | it comes with `--engine` |

**To compare `operator` with the engine,** run this from the root of an
up-to-date checkout on the server. It loads the installer's stamp check
without running any provisioning step.

```sh
bash -e -o pipefail <<'CHECK'
. deploy/provision.sh
bin=/opt/trend-investing/bin
engine=$(build_stamp "$bin/ti-engine") || { echo "ti-engine: ${engine:-check failed}" >&2; exit 1; }
echo "ti-engine: $engine"
operator=$(build_stamp "$bin/operator") || { echo "operator: ${operator:-check failed}" >&2; exit 1; }
echo "operator: $operator"
test "$engine" = "$operator" || exit 1
echo "Stamps match"
CHECK
```

**Do not approve a fresh run unless the command succeeds and prints
`Stamps match`.** Both programs must pass the check in “Installing a build”
and name the same build. A truncated stamp fails even if its remaining text
matches the other program.

Matching stamps alone cannot show altered bytes. When a kept build has
the same engine and holds a verified `operator` (its checksum matches, and
for the hand-installed `initial` build its stamp is the engine's),
`ti-release --status` compares `operator` with that build's copy byte for
byte. It relies on the build stamps and `bin/BUILD` only after confirming
that no kept build supplies that operator.
Follow the table above for any warning. If the stamps match but the status
says `UNPROVED` and there is a current release tag (not before the first
release, and not after a rollback to `initial`), run
`sudo ti-release <the current tag>` to restore the right copy if a kept build
has it, then check the status and stamps again. With no current release tag,
use the verified manual replacement steps below.

Before approval, check for a clear status (no `WARNING` or `UNPROVED`).
For a released engine, also download `checksums.txt` from the GitHub release
the engine's line names and compare its `operator` line with
`sha256sum /opt/trend-investing/bin/operator`. If the sum differs, the
status still says `UNPROVED`, or the engine has no release, put a verified
`operator` there by hand as described below. After that replacement, repeat
the stamp check. Only if it succeeds can you approve despite a remaining
`UNPROVED` (`bin/BUILD` may be wrong). An unfinished engine install still
requires the recovery in the table above.

At an approved upgrade, `sudo ti-release --engine <tag>` replaces both.
To keep the engine, download `operator` and `checksums.txt` from the GitHub
release the engine's line names, and check that `sha256sum operator` is
the sum `checksums.txt` gives. That catches only a damaged download, so
download `attestation.sigstore.json` from the same release too and check
the build attestation as `ti-release` does.

```sh
build=v1.2.3   # the release the engine's line names
repo=richard-whittemore/TrendInvesting
commit=$(curl -fsSL -H 'Accept: application/vnd.github.sha' "https://api.github.com/repos/$repo/commits/refs/tags/$build")
[[ $commit =~ ^[0-9a-f]{40}$ ]] && gh attestation verify operator --repo "$repo" --bundle attestation.sigstore.json \
  --signer-workflow "$repo/.github/workflows/release.yml" --source-ref "refs/tags/$build" \
  --source-digest "$commit" --deny-self-hosted-runners
```

If it fails, or `gh` prints nothing because the commit could not be looked up, stop and install nothing. Only once `gh` says that the verification succeeded, run `sudo install -m 0755 operator /opt/trend-investing/bin/operator`. If the engine is not from a release, build `operator` from its commit with `deploy/build-engine.sh`. Then compare again, and again after any `ti-release` run that says `operator: changed`.

The `ti-release` before this change moved `operator` with every release. Install the new one first, with `sudo deploy/release.sh --install` from an up-to-date checkout. Then a release can go on without the engine.

**A shadow-replay FAIL holds back the engine and `operator`, and no other program.** Each release carries the result of replaying the committed synthetic logs with its engine (`shadow-replay.txt`, whose last line is `PASS` or `FAIL`, and `shadow-replay.sha256`; [shadow replay](shadow-replay.md), "In the release and nightly on main"). A normal `sudo ti-release <tag>` keeps the two files with the build in `/opt/trend-investing/releases/<tag>/` when the release has them, and never judges them, so the dashboard, the reporter, the Gateway programs and the others install whatever the result says, or without one. With `--engine`, `ti-release` fetches it and installs nothing, the other programs included, unless it is there, matches its checksum, is attested for the tag's commit and ends in `PASS`. `--engine --rollback` makes the same check on the files kept with the previous build, except for the hand-installed build (`initial`), which was never a release. A release made before results were published has none and is refused with `--engine`, and so is a rollback to its engine. If either file fails to download without `--engine`, a full reinstall of the current tag keeps the existing pair when both are regular files. It stops before installing if it cannot discard a partial download, inspect the kept files or copy the pair. With no complete pair to keep, or on a different tag, the install goes ahead without a result and a later engine rollback to that release is refused. A full reinstall can fetch the files again. A repeat that reports `already installed; nothing to do` skips the download. You can also restore both files by hand (“Rolling back” in the [deployment runbook](../runbooks/lightsail-deployment.md#upgrading-tag-release-ti-release)). A published release that says `FAIL` (or whose verdict could not be read) opens an issue in this repository titled "Shadow replay FAIL: the release's engine is held back", or adds a comment to the one already open; like the failed-release issue it does not page, and you close it once a later release says `PASS`. There is no flag to override it: install the engine from a later release that says `PASS`. A `ti-release` installed before this check existed does not make it: run `sudo deploy/release.sh --install` from an up-to-date checkout once before the next `--engine`.

**Installing the engine is a separate owner step.** A normal release leaves the engine on its current build because crash recovery must use the build that wrote its durable log (ADR 0027 §6). Only at an approved fresh run, stop all engine instances yourself (including `ti-engine@boost` and `ti-engine@trad-ira` when running), follow [Restarting an engine](../runbooks/durable-log.md#restarting-an-engine), then run `sudo ti-release --engine v1.2.3`. This also works when the other programs already have that tag. It refuses if any `ti-engine@*` unit is active, failed, starting, stopping or reloading, or if systemd cannot answer; it names the remedy. The command installs the engine and its `operator` but never stops or starts one: complete the runbook's approval and start steps yourself. It also refuses a release whose shadow-replay result is not a `PASS` (above). It cannot check that you have approved the fresh run. **Install pre-check for the build that refuses a Boost start while a log sits in quarantine:** the nine Boost logs set aside at the 2026-12-24 install are still in `engines/boost/quarantine/`; move them to an evidence folder first, as [A log set aside in quarantine](restart.md#a-log-set-aside-in-quarantine) says, or Boost's next start refuses.

**What a release carries.** One list, printed by `ti-release --programs`, names every program a release carries and gives each exactly one install class; the release workflow builds, checksums, attests and publishes that list, and a test fails if the workflow, the build script or the provisioner drift from it. The classes say when a program may be installed: `auto` for the programs that never trade (`ti-reporter`, `ti-dashboard`, `journal-query`, `universe-rank`), `weekend` for the Gateway path (`ti-gateway-start`, `ti-gateway-heal`), and `engine` for `ti-engine` and `operator`, which move to a new engine build only with `--engine` at an approved fresh run. Of the two, the shadow replay runs `ti-engine`, by name: `scripts/shadow-replay/engine-program.sh` finds it in the list for the release and the nightly run. `ti-release` reads the class on every run: it installs every `auto` and `weekend` program on each run, installs an `engine`-class program only with `--engine` (the one exception is the installed engine's own `operator`, above), and refuses to run, installing nothing, if any entry has a class it does not know. An ordinary run installs the `weekend` programs at once, on any day, exactly like the `auto` ones; only `--auto-only` (below) leaves them.

**Installing by class.** `sudo ti-release --auto-only vX.Y.Z` is an ordinary install that moves only the `auto` programs. The `weekend` programs stay on the build they are on, the engine and `operator` are treated as in any run without `--engine`, and the output names each program it left. Run `sudo ti-release vX.Y.Z` with the same tag later to move the rest. It cannot be combined with `--engine` or `--rollback`.

So programs can be on different releases. `ti-release --installed` prints each program and its release tag, and `--status` shows the same list under `tag of each program:`. The installed file decides: a tag is printed only when the program's SHA-256 is the one recorded for that tag, or the one in a kept release's checksums. Otherwise it says `unknown`: a hand-built program, one replaced by hand, or one an install had replaced when it was cut short. `unknown` is never a guess, and the automatic-install decision refuses everything while an `auto` or `weekend` program is `unknown`; an ordinary `sudo ti-release <tag>` puts that right, with a newer tag or the current one. The hand-built engine and `operator` say `unknown` until the first `--engine` install, which stops nothing.

**Repeating the current tag.** With `--engine`, even a matching pair goes through the full install, including the shadow-replay check. Without `--engine`, if a kept build supplies the installed engine's own `operator`, the normal install also runs, even with `--auto-only` and even if `operator` already matches. If the source check is inconclusive, the normal install runs and checks again. It compares `operator` when it finds a source and replaces it if the comparison fails. Both runs fetch and verify the release again and restart the dashboard on success.

Only a run without `--engine` that confirms there is no such `operator` source can report `already installed; nothing to do`. It checks the selected `auto` and `weekend` programs in `/opt/trend-investing/bin` (only `auto` with `--auto-only`). Each must be a regular file with mode `0755` and the SHA-256 recorded in the kept build's `checksums.txt`. A missing program, different bytes, or a program the build held back or did not keep calls for the normal install.

The check stops before downloading or changing anything, including `.engine-before/pending`, in each of these cases.

- It cannot inspect `.tags`, read `checksums.txt` or an existing `.tags`, or find a required checksum or tag in those files. Check the named record and its permissions before retrying.
- A selected entry in `bin/` is a link, has the wrong mode, or `is not a regular file or could not be read`. This check applies even when an older release did not keep the program. Inspect the named entry and its permissions. For a directory, pipe or unreadable entry, have the owner resolve the problem before retrying.

For a link or a wrong mode, `ti-release` prints an install command only when the kept program is a regular file that matches its recorded SHA-256. An older build can contain a file that its `checksums.txt` does not list. Never use that file for repair. A program held back on an earlier tag (after `--auto-only`) gets no command either: the kept build holds only the newer tag's copy, and installing it would leave the records naming the wrong version. If the message says the build has no verified copy, or that the program is recorded on another tag, restore a verified regular file of the recorded version with mode `0755` by hand before retrying.

If the message gives a command, use the paths it prints. For example, run `sudo install -T -m 0755 /opt/trend-investing/releases/v1.2.3/ti-reporter /opt/trend-investing/bin/ti-reporter`. The GNU `-T` option treats the destination as the exact file name, so a link to a directory cannot redirect the install into that directory. Check the installed SHA-256 against the build's `checksums.txt`, then repeat the original command.

The saved build must pass its checksums and generation check even if the installed files match. Each line in `.tags` that names the saved build's own tag must match the SHA-256 for that program in `checksums.txt`. If a digest disagrees, or if `.tags` is present and `.programs` is missing or says `six`, `ti-release` refuses. An `--engine` retry leaves `.engine-before/pending` in place in either case. If the current build's folder or its `checksums.txt` is gone, the run refuses, changing nothing.

The record is a file, `.tags`, in each kept build's folder: one `program tag sha256` line for every program as it was when that install finished. A server from before this file needs no step: its programs are recognised from the kept release's checksums, and the file is written at the next install. If the saved file is damaged, `ti-release` refuses the next install or rollback without changing anything (`the tag list ... is damaged`). Before saving a new build, `ti-release` also checks the new `.tags` against the incoming tag and its `checksums.txt`. If a held-back program claims that tag with an older digest, the error names `.staging/.tags`. The installer tries to put back the programs it moved and exits with status 1 without saving the new build. Before retrying, compare the held-back program's installed SHA-256 with the checksum published for the tag that the current build's `.tags` names.

For a link, unreadable metadata or an interrupted install, stop and follow “Release state” below. For `the tag list ... is damaged` in an otherwise complete install, check which build the message names. If it is the previous build's, only `--rollback` is refused, until you install a newer tag. If it is the current build's, run `ti-release --installed` and note what it says, move the file out of the folder (`sudo mv /opt/trend-investing/releases/<tag>/.tags /root/`), and run `sudo ti-release <newer tag>` without `--auto-only`. If that build was installed whole, nothing is lost. If it was installed with `--auto-only`, the build now reads as carrying its own `weekend` programs, which were never installed: should the new install fail, or should you roll back from it, the `weekend` programs go to that build's release instead of the older one they were on. Do that one at a weekend.

`--rollback` undoes the last install: it puts back the programs that install moved, which it reads from `releases/moved` (a list that is damaged or cut short is refused, changing nothing: install a newer tag), and touches no other, even one you replaced by hand before or since. So after an `--auto-only` install it puts back the `auto` programs only. After an ordinary install over an `--auto-only` one, it puts the `weekend` programs back on the older release they were on, from a copy kept with the previous build; if that copy is missing it refuses, changing nothing. A failed install tries to put back only what it moved. If an install finished but its last step was cut short, its own list waits in `releases/moved.next`; should that list be there but unreadable (empty or cut short), the next install cannot tell what that install moved, so it removes `releases/moved` rather than trust an older list. `--rollback` then refuses until an install records a new list. Install a newer tag. Repeating the current tag leaves rollback blocked if it reports `already installed; nothing to do`. If that install was itself unfinished, the command that finishes it, even with `--auto-only`, counts every program but the engine as what the next `--rollback` puts back.

**After an install or rollback that died** (a power cut, a kill), `releases/installing` stays, and `--status` says `programs install: UNFINISHED`. The same holds for one that ends saying the programs `could not be forced to disk`: check the disk first, then go on as here (that run has already cleared its lock). If `.replaced` exists, stop and follow “Release state” below before trying to finish. Programs may then be from two builds, so `--rollback` refuses, and `--auto-only` refuses too if the dead run could have moved a `weekend` program. Clear the lock as the runbook says, then run the command that `--status` or the message gives, `sudo ti-release <tag>`, or `sudo ti-release --auto-only <tag>` when the run left the `weekend` programs alone (without the flag it would move them too): a newer tag, the same one again, or the current one to go back to it whole (the hand-installed build has no tag, so from it use a release's). After that `--rollback` works again. A run that died between recording the previous build and the current one needs no extra step: its programs were already in and checked, so `--status` names that build as `current:`, and the next `ti-release` run records it before it does anything else and says so. The install still counts as unfinished until you finish it. A rollback to a build that held programs back (an `--auto-only` build, or one saved by an older `ti-release`) puts those programs back from the copies kept with it, which may be the only copies, so the next run removes those copies only once it has checked each program they stand for against the checksum recorded beside its copy. If an installed program is not that copy, that run prints `ALERT: the last run died as it recorded <tag>, and the installed <program> is not the copy kept with <tag>`, then why: `its bytes differ from that copy`, `it is not in /opt/trend-investing/bin`, `no checksum was recorded for that copy`, or `its copy is missing, though its checksum was recorded` (that checksum is the only record of what should be installed, so it is never passed over and deleted), and `it may have been lost, removed or replaced since` (a power cut can lose it, but so can a later hand install of a newer program). It changes nothing, and every run after it stops the same way: the copies, their `.sha256` files, `current`, `previous` and `installing` are left exactly as they were. Stop and ask the owner, who decides which program should be installed; do not just restore the kept copy. Check the disk first. For `its copy is missing, though its checksum was recorded`, the copy cannot come back, so the stop does not clear by itself. If the installed program's `sha256sum` equals the first line of that `.sha256` file, the message says instead that the installed program `has the bytes recorded for the copy kept with <tag>`, `so it is the recorded copy`: once it is known good, remove that `.sha256` file, and the copy's `.tmp` if it is there, by hand (`sudo rm /opt/trend-investing/releases/<tag>/<the copy>.sha256`), then run `ti-release` again, which records the build and finishes as above. If it does not match, stop and ask the owner as for the other reasons. For the other reasons, the stop clears once the installed program's `sha256sum` equals the first line of the copy's `.sha256` file, for example by installing that program from the release its tag names, or the copy itself once it matches that line (`sudo install -m 0755 <the copy> /opt/trend-investing/bin/<program>`); then run `ti-release` again, which records the build and finishes as above. If the owner decides the installed program is the one to keep (a newer one installed by hand, say), move the kept copy and its `.sha256` file out of the build's folder once the installed program is known good (`sudo mv /opt/trend-investing/releases/<tag>/<the copy> /opt/trend-investing/releases/<tag>/<the copy>.sha256 /root/`): a program with no kept copy is not checked, so the next `ti-release` run records the build and finishes as above. If neither matches and the owner does not keep the installed program, leave everything as it is: there is no good copy of that program on the server, and the owner decides how to rebuild it. If the `.sha256` file itself is missing, nothing on the server says what the copy should be: leave everything as it is and let the owner decide. That run also forces the installed programs and `bin/` to disk before it removes the copies; if that fails, it ends saying its programs `could not be forced to disk, so the copies kept with <tag> were left`, changing nothing: check the disk, then run `ti-release` again. It forces the build's folder to disk after it removes them and before it records the build; if that fails, it ends with `ALERT: ... could not be forced to disk after the copies kept with it were removed`, with the records and the mark as they were: check the disk, then run `ti-release` again. For the same reason a rollback, or a failed install that puts a build back, forces the programs it put back, and `bin/`, to disk before it records anything or removes a kept copy: if that fails, a rollback ends saying `<tag> is installed but could not be forced to disk, so the records still name <current tag>, the copies kept with <tag> were left`, and a failed install says `the programs put back could not be forced to disk, so the copies kept with <tag> were left`, with the records, the copies and the mark as they were. A failed install that put a build back also forces that build's folder to disk once the copies kept with it are gone; if that fails, it says `the folder ... could not be forced to disk after its kept copies were removed` and keeps the mark. A rollback does the same once it removes the copies kept with the build it rolls back to: if that fails, it ends with `ALERT: the folder ... could not be forced to disk`, then `after the copies kept with it were removed` when there were any, or `after a kept copy or its checksum could not be removed` when a copy or its `.sha256` file is left, then `so previous names <tag you were leaving>, current is still <tag you were leaving> on disk, and ... installing is kept: sudo ti-release --status shows <tag you rolled back to> as current:`. The programs of the build you rolled back to are already in; only its record and the mark are left. Check the disk, then run `sudo ti-release --status`: it shows the build you rolled back to as `current:` and `programs install: UNFINISHED`. When a copy or its checksum was left, the message says `Check the disk, remove what the WARNING or ALERT above names (the copy, its .sha256, or both) by hand once the installed programs are known good, then finish it`: do it in that order, because what is left can stop the finishing run. When a copy is left whose `.sha256` file is gone, it says instead `Check the disk, keep every copy and checksum left in /opt/trend-investing/releases/<tag> in place, and stop and ask the owner to decide which program should be installed`, then names the finishing command, which stops until then: remove nothing, because nothing on the server says what that copy should be, and removing it by hand would pass over the owner's decision. Those stops apply to the programs the rollback moved (the ones `releases/installing` names): a copy or `.sha256` file left with a program it did not touch is not checked, and the finishing run's cleanup simply tries to remove it again. For a program the rollback moved, with only the copy left, it stops with `no checksum was recorded for that copy`; with only the `.sha256` file left, with `its copy is missing, though its checksum was recorded`; with both left, it tries to remove them again, and stops with `a copy kept with it could not be removed` if it still cannot. Finish with the command the message prints, `sudo ti-release <the tag shown as current:>` (with `--auto-only` only when `--status` prints it), which records that build, installs it again and clears the mark; `--status` then shows the tag you were leaving as `previous:`. When the build you rolled back to held `weekend` programs back (an `--auto-only` build), the rollback put back the older `weekend` programs from the copies kept with it, and finishing without `--auto-only` replaces them with that tag's own, and the message says `it also replaces the weekend programs put back from the copies kept with <tag> with that tag's own, so run it at a weekend`: do that at a weekend. If `current:` is the hand-installed build (`initial`), there is no tag to finish with: the message says `Check the disk, keep any copies and checksums left in /opt/trend-investing/releases/initial, and stop and ask the owner`. Remove nothing there; what is left may be the only record of a program. After an `--engine --rollback` to a tagged build, `engine install: UNFINISHED` stays too, and the message says so: the finishing command it prints is `sudo ti-release --engine <the tag shown as current:> at the approved fresh run`, run then like every engine install; it also moves the `weekend` programs, because `--engine` and `--auto-only` cannot be combined. Do not install the tag you were leaving, or a newer one, unless the owner wants the rollback undone: either installs normally, exit 0, and the rollback is gone. `--rollback` refuses until the mark is cleared (`Finish it first: sudo ti-release <tag>`), and so does `--auto-only` when the rollback moved a `weekend` program; each first records the build and keeps the mark. After the other failures above, check the disk, then run the command the message prints. After a rollback that is `sudo ti-release <current tag>`, which finishes the run on the build you were leaving: then roll back again. From the hand-installed build (`initial`), which has no tag, it names the tag you were rolling back to instead: installing that finishes the rollback, with no second one. After a failed install it is `sudo ti-release <a good tag>`: pick a release you know is good, not necessarily the one that failed. Either command carries `--auto-only` when the run moved no `weekend` program, so it leaves the `weekend` programs where they are. After an `--engine --rollback` the previous build's engine is already in, so `engine install: UNFINISHED` stays too, and the printed `sudo ti-release --engine <tag>` is run at the approved fresh run, like every engine install. If `--status` ever shows the same tag as `current:` and `previous:`, the records can't say which build is installed: install that tag again. It is installed, not skipped as already there, and it leaves no previous build, so `--rollback` refuses until the next install. The same goes for an install that starts from such records: it removes the `previous:` name first, so if it fails, `--status` shows none. If it was an `--engine` run whose engine was put back but `could not be forced to disk`, `--status` says `engine install: UNFINISHED` and the engine snapshot is kept: check the disk, then run `sudo ti-release --engine <tag>` at the approved fresh run. After an `--engine --rollback` whose last flush fails, the printed `--engine` command also moves the `weekend` programs, because `--engine` and `--auto-only` cannot be combined.

**Deploy order:** a `ti-release` from before this change does not know about `.tags` and would treat an `--auto-only` build as a whole one. Install the new one with `sudo deploy/release.sh --install`, and do not go back to the older script after an `--auto-only` install.

**Asking again before the swap.** `sudo ti-release --confirm PROGRAM vX.Y.Z` works with or without `--auto-only`. After the download, verification and any waits, `ti-release` asks PROGRAM just before the swap. The first argument is the tag. Each remaining argument names one program this run would replace, even if its bytes already match. An auto-only run might invoke PROGRAM this way.

```text
PROGRAM v1.1.0 ti-reporter ti-dashboard journal-query universe-rank
```

PROGRAM must say yes only if **every named program** is still permitted. A whole release allowed on Sunday can lose permission for the Gateway programs on Monday. In that case refuse the whole run. PROGRAM must also leave a margin for the time from its yes to the end of the install. A yes at 10:29Z alone cannot guarantee that the install will finish before 10:30Z.

- Exit 0 lets the install go ahead. `ti-release` checks the engine units again first.
- Exit 11 means held. `ti-release` installs nothing and exits 11.
- Any other answer or a timeout makes `ti-release` install nothing and exit 1.

`deploy/auto_install.py` cannot serve as PROGRAM on its own. It returns 0 for nothing to do, 10 for permission to install the names it prints, 11 for held and 1 for refusal. A wrapper must check the requested tag and turn 10 into 0 only if every requested name is in that list, or is an `auto` or `weekend` program already on the requested tag in `ti-release --installed`. That tag is shown only for a program whose SHA-256 is the one recorded for it, and a published release is not changed afterwards, so replacing the program changes nothing. `operator` never counts this way: it goes back to the engine's build, not to the requested tag. Without that second case, a weekend run could never finish a tag that `--auto-only` installed during the week: the run names the `auto` programs again, and the decision no longer lists them. If any name meets neither, return 1. Keep 11 and turn every other code, including 0, into 1.

An install through PROGRAM may put `operator` back on the **installed engine's own build**, never on a newer build. When `match_operator` would do that, the question includes `operator` and the install summary reports `operator: changed` if it moves. The decision script currently leaves `operator` off its list, so a wrapper using that list must refuse a run that needs this repair.

By default the question has 20 seconds. The maintenance window must have at least 140 seconds left before the question, allowing 120 seconds for the install. For rehearsals, `TI_RELEASE_CONFIRM_WAIT` sets the question's share to 1 through 180 whole seconds in decimal without leading zeros. An empty or invalid setting stops the run before download. On timeout `ti-release` stops only PROGRAM. It prints the output collected up to the answer or timeout without waiting for children. A yes counts only if that output has also been printed inside the same time. If `ti-release` can't finish printing it in time, because whatever reads its output has stalled (an SSH connection, say) and the buffer between them is full, the run is refused and nothing is installed.

After a no the installed programs and their records stay as they were before the question. `ti-release` leaves the dashboard alone and closes any window it opened. PROGRAM runs as root. Give its absolute path and make sure it belongs to the user running `ti-release` and no other user can write it. Otherwise the run is refused before download. `ti-release` does not check the folders above it. Nothing is asked when there is nothing to replace. You cannot combine `--confirm` with `--engine` or `--rollback`. Nothing uses this check, and nothing is planned to ("Automatic installs", below).

**Automatic installs: there are none, by the owner's decision (2026-12-17).** No timer installs a release, and none is planned. Every install is a command that you, or the agent session looking after the server, choose to run. It goes in by group:

- **`auto` programs** (reporter, dashboard, journal-query, universe-rank): `sudo ti-release --auto-only vX.Y.Z`, on any day, outside the times below.
- **`weekend` programs** (the Gateway path): `sudo ti-release vX.Y.Z` on a Saturday or Sunday UTC, in one batch.
- **The engine and `operator`**: `--engine`, by hand, only at an approved fresh run (above).

When not to install, in UTC:

- On any day, never from 10:30 to 14:30 or from 04:40 to 06:00.
- On a trading day, never from 20:35 to 21:15, and never from 25 minutes before that day's real close to 20 minutes after it. That covers summer time and early closes.

Both ends of each period are forbidden. Leave time for the install to finish before the next one begins.

**`ti-release` checks neither the time nor the day.** Check both yourself before you run it. It does not stop you installing an older tag either: install the newest release, and use `--rollback` to go back.

There is no kill switch for automatic installs, because there is nothing to stop. Creating a file for one has no effect. The `--kill-switch` option of `deploy/auto_install.py` is left over from the earlier plan.

`deploy/auto_install.py` was written before this decision. It works out which programs these groups and times allow, but it installs nothing, nothing runs it, and it is not on the server. `--confirm` (above) was written for the same plan, and nothing uses it.

**Upgrading from the six-program `ti-release`.** A build saved before `ti-gateway-heal` and `universe-rank` joined the release carries neither, and is marked as a six-program build. `ti-release` still accepts it as the build being replaced, as a rollback target and as the build put back after a failed upgrade, and checks every program it lists against its checksums (a mismatch or a name it does not know refuses it). A new release must carry every program. Before the first upgrade, `provision.sh services` keeps installing those two from the staged build, because the installed release does not carry them; the upgrade installs them from the release and keeps the copies that were installed with the six-program build, so a failed upgrade puts them back, and after a successful one a `--rollback` to the six-program build puts them back too. A rollback away from a six-program build keeps the copies installed then in the same way, so if that rollback fails they are put back with the build. Once copies have been put back, they are removed, so the next upgrade keeps whatever is installed then (a newer one that `provision.sh services` installed meanwhile), never the older copy. The copies are kept only after the last refusal, just before the install, so a run refused earlier (no maintenance window, an engine unit mid-restart) keeps nothing. Each kept copy's SHA-256 is recorded beside it (`.<program>-installed.sha256`, `.starter-installed.sha256` for the starter) and checked before the copy is installed: a copy that does not match, has no recorded checksum, or is gone while its checksum is there, refuses the upgrade or rollback before anything is installed (`a copy kept with the ... build failed its check`). The `ti-release` before this one kept the starter with a five-program build without a checksum and left that `.starter-installed` in the current build's folder after any upgrade that failed and was put back, or was refused: such a copy that is byte-identical to the installed `ti-gateway-start` is dropped and kept again from the installed one, with its checksum; one that differs from it still refuses. A copy kept by a run that is then refused is removed with its checksum, so a refused run leaves neither behind, and a copy that fails at the moment it would be installed is not installed (`ALERT: the previous <program> was NOT put back`). A copy whose recorded `.sha256` is there but whose file is gone by the time it would be installed fails the same way (`the kept copy ... is missing`): the checksum is written before the copy and before anything is replaced, so it says the copy was needed, unless a run was killed as it kept or removed that copy ("If a release fails part way" below says how to tell and what to remove). Every kept copy is checked before any is put back, so then none of them is put back, each failing one is named, and a failed install keeps `releases/installing` and those checksums and ends saying the build `could NOT be put back`. Remove such a copy and its `.sha256` by hand only once the program installed now is known good, or install the program it stood for with `provision.sh services`. The six-program `ti-release`, installing a release that carries eight programs, saved that release's whole `checksums.txt` but only its own six programs: in a build marked as six-program, a listed `ti-gateway-heal` or `universe-rank` whose file is not in the folder is treated as not carried, so that build too can be upgraded from, rolled back to and put back. Rolling back to a six-program build that holds no kept copy of `ti-gateway-heal` or `universe-rank` (the upgrade away from it was made by a `ti-release` that did not keep them after a success) leaves that program as installed; to put the earlier one back, run `provision.sh services` with that build staged, which installs the programs the current build does not carry. This works only for a build made by a `deploy/build-engine.sh` that writes `checksums.txt` ("Installing a build"): services refuses an older build, and building an older commit runs that commit's own build script, which writes none. For such a build, the earlier program cannot be put back this way; install a newer build of it instead, from a current commit. The Python adapters and the data jobs are not in a release: they still install with `provision.sh`.

Two things it never does. It never stops or starts an engine. And nothing is ever deployed because something was merged: a merge can make a tag and publish a release by itself, but only the command you run installs it.

**Release state.** Before an install or rollback, `ti-release` checks `current` and `previous` in `/opt/trend-investing/releases/`. Each file that exists must be a readable, regular file with one line naming a release tag or `initial` (the build installed by hand). Each named build folder that exists must be a real directory. The move lists `moved` and `moved.next` and the `installing` mark, if present, must be regular files that can be read to the end, and `.engine-before/pending`, if present, must be a regular file. `.engine-before` and the engine snapshot `.engine-before/initial`, if present, must be real directories, never symbolic links, because an unfinished `--engine` install puts the engine back from that snapshot. No entry directly in `releases/` may be a symbolic link, whatever its name, even one made only of newlines (the refusal shows such a name escaped, for example `\n`). A first install saves the programs in `bin/` as `initial` only when `current`, `previous`, `installing` and `moved` are all absent and there is no `initial/` or release-tag folder.

For malformed or inconsistent state, the run stops with the programs, records and saved builds unchanged, except after `could not write <path>.new`, which can come after the programs were replaced (its row below says what to check). `sudo ti-release --status` names the problem and still exits zero. `ti-release --installed` writes the reason to standard error and still prints one line per program on standard output, with every tag `unknown`.

| What you see | What to check |
| --- | --- |
| `releases is not a directory` or `releases is a symbolic link` | Leave the lock and the link target alone. Even a working link is refused before locking or reading records. Have the owner verify and restore the real release directory. |
| `cannot check saved builds` | Check the disk and permissions. The run could not list the folder or inspect an entry, so it cannot establish that this is a first install. |
| `could not write <path>.new` | Check the disk and permissions. If the error says `File exists`, an entry appeared after the temporary file was removed, and the run refused to write through it. This can happen after the programs were replaced, so the records may not yet name what is installed. Leave the entry and any link target alone and have the owner inspect it before anyone retries: a retry removes an entry that is not a symbolic link without reporting it. Then run `sudo ti-release --status` before retrying, since programs may already have changed. |
| `malformed` followed by `current` or `previous` | Check the disk, file permissions and contents. A link, directory, empty file, extra line or invalid name stops the run. |
| `malformed` followed by a build folder | Check the disk and permissions. Leave the entry and any link target alone for the owner. Even a working link could redirect reads or writes outside the release directory. |
| `current is missing but previous exists` | Check which build is installed and which one was kept for rollback. |
| `current and previous are missing but a saved build exists` | Check the saved folders against `bin/`. Even a lone `initial/` could be the only copy of an earlier build. An interrupted first snapshot looks the same, so retrying cannot replace it. |
| `current and previous are missing but installing exists` | Keep the marker. A managed install may have replaced only some programs. Check the move list and installed bytes and recover the records from trusted copies. |
| `current and previous are missing but moved exists` | Stop and preserve the move list. A completed install leaves this rollback record. If it survives with no records, the owner must investigate before any first snapshot. |
| `malformed` followed by `moved` | Check the disk, permissions and file type. Whatever the records say, the move list must be a regular file: a link, even to a well-formed list, a directory or an error inspecting it stops every install and rollback, because a list reached through a link may name other programs than the last move. Preserve the entry and any link target for the owner. |
| `malformed` followed by `moved.next` | The same as for `moved`: the next move list, which an unfinished run leaves and the next run turns into `moved`, must be a regular file that can be read. A link, even to a well-formed list, or a list that cannot be read stops every install and rollback. Preserve the entry and any link target for the owner. |
| `names no auto or weekend program` | The move list names only the engine pair. No writer makes such a list, so it is damaged: a rollback, with or without `--engine`, would swap `current` and `previous` while every application program stayed on the current build. Nothing changed. Roll forward with `sudo ti-release <newer tag>`. |
| `malformed` followed by `.engine-before` or `.engine-before/initial` | Nothing changed. The engine snapshot, which an unfinished `--engine` install puts back as the engine from before, is a symbolic link, is not a directory, or could not be inspected. Through a link it could install a foreign engine. If `.engine-before` itself fails inspection, `--status` reports `engine install: UNFINISHED` and the `operator:` warning. It reads nothing through a linked folder. Do not approve a fresh run. Leave the entry and any link target alone for the owner, who restores the real snapshot folder before you retry. |
| `malformed` followed by `.engine-before/pending` | The mark is a link, has the wrong file type or cannot be inspected. Both `engine install: UNFINISHED` and the `operator:` warning appear. Leave the mark and snapshot in place. Check the disk and permissions and have the owner resolve the damaged entry before retrying. |
| `malformed` followed by any other entry in `releases/` | That entry is a symbolic link. A stray link beside the builds would be followed when old builds are pruned or a build folder is written, so every install, rollback and report refuses while one is there. Leave the link and its target alone for the owner, who removes the stray link before you retry. |
| `malformed releases/<tag>` with `nothing changed` (the tag's folder is a link), `releases/<tag> is a link or not a directory` (it is a file or other non-directory), or `releases/<tag>/TAG is a link or not a regular file` | Nothing was installed or written. A linked tag folder is refused with the other release-state checks, before any download. Replacing a saved build renames its folder and writes a `TAG` note into it, so a link there could send that write outside the release directory or onto a record. Leave the entry and any link target alone for the owner, who restores the real folder (or removes the stray entry) before you retry. |
| `WARNING: the tag list ... is damaged` from `--status` or `--installed` | The report still runs, but the tags read from that build's `.tags` may be wrong, so do not rely on them. `--installed` then prints every tag `unknown`, so nothing reading it takes a tag as proved. Treat it as `the tag list ... is damaged` under "Installing by class" above: the next install or rollback that needs the file refuses until it is dealt with. |
| `malformed` followed by `.replaced` | Stop. Check the disk and permissions. Only a real directory can hold the original build here. Preserve the entry and any link target for the owner. |
| `malformed` followed by `.tags` or `cannot verify` naming `.tags` | Check permissions and file type. Links, pipes and errors inspecting, opening or reading the file stop the run. Preserve any kept copies and restore the original regular file from a trusted copy. A missing list on an older build is allowed. |
| `malformed` followed by `installing` | If present, the marker must be a regular file that can be read to the end. Any link, even a dangling one, or a read error stops the run. When both records name the same build, check that the complete move list names that build and that the other build's folder is a real directory with valid checksums and, if present, a valid `.tags` file. |

Keep all records and saved builds while investigating. Compare the installed programs with the saved builds and their `checksums.txt` and `.tags` files where available. Restore an affected record from a trusted copy only after confirming what it should contain. Never delete records to force a first install.

**Interrupted first snapshot.** Check the disk and run `sudo ti-release --status` before retrying. Confirm that no release is running.

- If `current` already names `initial`, keep `releases/initial/` in place. The rename succeeded. Verify the snapshot against `bin/` before retrying.
- If both records are absent and `releases/initial/` remains, the next install will refuse. Confirm that this was the first install over programs installed by hand, with no earlier managed release and neither `installing` nor `moved` present. Verify every entry in `initial/checksums.txt` against the files in `initial/`. Compare every program byte for byte with `bin/`, including `BUILD` if present, and check that no program is missing from the snapshot or its checksums. Only in this case, once everything matches, may you remove `releases/initial/` by hand and retry. Alternatively, keep the verified snapshot and restore `releases/current` from a trusted copy naming `initial`.

If anything differs or the history is uncertain, keep the folder and ask the owner to investigate before proceeding.

Each record, including the first `current`, is written to a fresh file and flushed to disk, then renamed into place. The release directory is flushed before the next step. If you see `could not record`, check the disk and run `sudo ti-release --status` before retrying. The rename may already have happened. On a reinstall, `.replaced` protects the original until both records and the replacement files have been flushed. An interruption can leave it without a `TAG` note. If the engine snapshot check at the start of an `--engine` run fails, `ti-release` leaves any existing `.replaced` and `.staging` directories untouched.

**If both `.replaced` and `releases/<tag>` exist, stop and keep both.** Moving `.replaced` onto an occupied folder nests the original inside the replacement. A later cleanup could delete both. Ask the owner to check the disk, confirm no run is active and resolve any stale lock as the runbook directs.

1. Read the actual `current`, `previous` and `installing` files. **If `current` names `initial`, stop and keep both copies in place for the owner.** The hand-installed build has no release tag to reinstall. The script writes `previous` first. If the records now agree, `--status` can already show the destination as current. If either record changed, the tag is uncertain or a flush failed after publication, leave both copies in place for investigation.
2. If a whole reinstall of the previous tag without `--engine` failed **before either record changed**, verify the original rollback build in `.replaced` against the deployment history, checksums, `.tags` and kept weekend copies with their digests. The new folder can carry different weekend programs even with the same tag.
3. Proceed only if `current` still names the same release tag and the owner confirms the original is the rollback target. Then move the **new** folder to an unused name such as `releases/.aside-new-<tag>`. Confirm `releases/<tag>` is vacant, then restore `.replaced` to that name. Keep the parked folder. Finish the interrupted whole install with `sudo ti-release <current-tag>` using the unchanged current tag. Verify the installed programs and that the unfinished marker has cleared before any rollback.

`sudo ti-release --rollback` puts the previous build of the other programs back and leaves the engine and `operator` untouched. It refuses, changing nothing, a previous build that holds no `ti-gateway-start` (one saved or installed by hand before that program joined the release), or whose reporter does not know the CPU steal and network watchdog units once the installed reporter unit names them: roll forward to a newer tag instead. A rollback of the adapter past the build that sends market data in parts needs its delivery record rewritten first ([market data](market-data.md), "Installing this build, and rolling it back"). To roll the engine back too, use `sudo ti-release --engine --rollback` only at an approved fresh run, with all engine instances stopped. It refuses while an engine unit is starting or stopping, or, with --engine, running or failed; it also refuses while reloading. Wait for a transition to finish; for a failed engine follow “Resume after a crash” in `docs/runbooks/durable-log.md`. Only once the owner has decided it is a fresh run, `systemctl reset-failed ti-engine@<instance>`. `--engine --rollback` installs the engine and `operator` from the previous **programs** release (it refuses a hand-installed build that lacks either), which may differ from the engine that was running. Compare `engine:` with `previous:` in `ti-release --status` first. It refuses, changing nothing, unless that release's kept shadow-replay result is a verified `PASS` (above; it needs `gh` and GitHub to check it); the hand-installed build needs none. For a build with no kept result, the runbook says how to go back by hand. The step-by-step is in `docs/runbooks/lightsail-deployment.md`, "Upgrading: tag, release, `ti-release`".

For an engine rollback to the hand-installed build, a missing or malformed `BUILD` gives the engine the name `initial`. If validation itself fails, the rollback stops with `could not inspect .../BUILD for engine rollback` and tries to put the current build back. Check the recovery message, the file and its permissions before retrying.

`ti-release` checks, before it installs anything, that each program matches the release's checksums, that each is a Linux program for this server, and that GitHub's build attestation says it was built by this repository's release workflow from exactly the commit the tag names, so an older release cannot be passed off under a newer tag. That check needs `gh`, which the first install puts on the server; without `gh`, `ti-release` refuses and installs nothing. It also refuses while any engine unit is starting or stopping (it asks again just before it swaps the programs), and treats a dashboard that comes up and then stops within a few seconds as not come back. If installing the programs or restarting the dashboard fails, it tries to put the current build back. For a failure recording or flushing an installed build, follow “Release state” above.

**If a release fails part way.** Before taking the install lock, marking an engine install or opening a maintenance window, every install and rollback writes a line to standard output, even when there is no wait for a quiet moment. If that write fails, `ti-release` exits 1 and reports `could not write to stdout; nothing replaced` on standard error. Fix the output destination before retrying.

If the reader goes away later, failed progress messages do not stop the swap, the attempt to put the old build back or the updates to the release records. If an `ALERT` or `WARNING` cannot be written to standard output, `ti-release` tries standard error for that line. A write that blocks can still stall the run. With `--confirm`, the answer must still be printed within the deadline before the swap (see “Asking again before the swap” above). If you lose the output, check `sudo ti-release --status` before deciding whether to retry.

If an install fails, the new build cannot be kept under `releases/`, or a rollback fails during the swap, `ti-release` tries to restore the build you started from. The command exits with status 1 in all three cases. It tries to close its maintenance window and remove its release lock before writing the final message to standard error. Closed or readerless output does not stop that cleanup. During those two steps `ti-release` ignores hang-up, Ctrl-C and stop signals (HUP, INT, TERM). `timeout` gives the close it runs (`ti-maintenance end`) those signals back, so a stalled close that honours the stop ends at `TI_RELEASE_CLOSE_WAIT` seconds. Read the whole final message.

- The final message can end with one or two ALERTs, after any `ALERT: the kept build is at ...` note. `; ALERT: the maintenance window could not be closed` means the close failed or did not finish within `TI_RELEASE_CLOSE_WAIT` seconds (1 to 25, default 25; `timeout` stops it 5 seconds later if it ignores the stop); the window ends by itself at its expiry, and whatever is still broken pages then. `; ALERT: the release lock could not be removed` means `releases/.lock` was kept: its pid file or folder could not be removed, scratch under `releases/` could not be removed, or the lock no longer names this run. The next `ti-release` refuses while it is there: check both installers with `sudo ti-release --status` and clear a stale lock as `docs/runbooks/lightsail-deployment.md`, "Upgrading", says. `ti-release` needs `timeout` (the server has it); without it, or with `TI_RELEASE_CLOSE_WAIT` outside 1 to 25, it installs nothing and says so.

- `was put back` on its own means recovery succeeded. The requested install or rollback still failed.
- `could NOT be put back` means the programs in `/opt/trend-investing/bin` may be a mix of builds. Read the `ALERT` above it. Check `sudo ti-release --status` and resolve any problem with the saved build under “Release state” before running the printed `sudo ti-release <a good tag>` command. Choose a release you know is good. Keep any `--auto-only` or `--engine` flag shown. Use `--engine` only at an approved fresh run with all engines stopped. The dashboard is not restarted or checked after such a recovery and nothing pages for it: check `systemctl status ti-dashboard` and `journalctl -u ti-dashboard` yourself.
- `was not fully put back: recovery is unfinished` means putting the build back did not finish, so the programs in `/opt/trend-investing/bin` may not all be that build's. Follow the `WARNING` or `ALERT` above it; the message lists what is unfinished. Only a message that ends `was put back`, with nothing after it, means recovery succeeded. If the engine, programs or build folder could not be forced to disk, check the disk before running the command in the warning. If the operator may not match the engine put back (no `operator` was kept with that engine), the engine snapshot's mark is kept, so `--status` says `engine install: UNFINISHED`: do not approve a fresh run until `sudo ti-release --engine <tag>` completes. If `releases/installing` could not be removed, `--rollback` is refused until `sudo ti-release <a good tag>` completes. If a copy kept with the build could not be removed, its checksum was removed, so no later put-back installs that copy and the next install is refused (`a copy kept with the current build ... failed its check`) until you remove the copy by hand. If the checksum could not be removed either, an `ALERT` names both, and the next install or rollback is refused (`a copy kept with the current build (<tag>) was left by a run that could not remove it`, nothing installed) until you remove both by hand, once the programs installed now are known good, since a later failed install would otherwise put that old copy back over a program installed meanwhile. If only the checksum is left, a `WARNING` names it, and the next install or rollback is refused before that (`the kept copy ... is missing, though its checksum ... was recorded`, then `a copy kept with the current build (<tag>) failed its check`, nothing installed), since a checksum whose copy is gone cannot be told from a lost copy; once the programs installed now are known good, remove that `.sha256` by hand. The refusal for a copy left with its checksum (`was left by a run that could not remove it`) is checked only when no unfinished-run mark is there: if the same message also lists `releases/installing could not be removed` or `the build folder could not be forced to disk`, the mark is kept, the next run takes over the unfinished one and is **not** refused for any copy left with its checksum, and an `ALERT` names every such copy. Then remove each copy it names and its `.sha256` by hand, once the programs installed now are known good, before you run `ti-release` again. A copy left without its checksum, or a checksum left alone without its copy, is still refused then (`failed its check`, nothing installed), so neither raises that `ALERT`: a checksum left alone is refused in every case, mark or no mark (`the kept copy ... is missing`); remove what the `WARNING` names by hand all the same. A checksum left alone is also what a run killed at the wrong moment leaves, between recording a kept copy's checksum and renaming the copy into place, or between removing a copy and its checksum, though no copy was lost. The refusal says how to tell: if the installed program's `sha256sum` equals the first line of that `.sha256` file, no copy was lost, so remove that `.sha256` file, and the `.tmp` beside it if there is one (the refusal names both), by hand, then run the same command again; if it differs or the program is missing, the copy is lost: stop and ask the owner which program should be installed. The one exception is a starter copy (`.starter-installed`) left without its checksum that is byte-identical to the installed `ti-gateway-start`: it stands for nothing the installed one does not, so the next install removes it and goes on, as for the copy an older `ti-release` left ("Upgrading from the six-program `ti-release`" above); one that differs still refuses. A rollback that cannot remove such a copy does the same and says so (it ends `the rollback to <tag> is installed and recorded, but a copy kept with <tag> could not be removed`, exit 1). The next run after one that died as it recorded its build, if it cannot remove such a copy, records nothing and installs nothing: it ends `the last run died as it recorded <tag>, and a copy kept with it could not be removed`, with the records and the mark as they were, so the run after it checks what is left against the installed programs again before it records the build ("After an install or rollback that died" above). If only a checksum was left, that run stops at it and changes nothing, even when the installed program `has the bytes recorded for the copy kept with <tag>`: remove each `.sha256` it names by hand, as it says, then run again. If the dashboard could not be confirmed active (it failed, or `systemctl` could not restart or ask about it), check `journalctl -u ti-dashboard` and `systemctl status ti-dashboard` yourself, since nothing pages for it, and verify that the service stays up after repair.

When replacing a saved build of the same tag, `ti-release` keeps the old copy in `.replaced` until it has forced the replacement and the `current` and `previous` pointers to disk. Only `.replaced` stops `ti-release`: it holds a build that could not be kept after a release, and while it is there `ti-release` prints an ALERT naming the build's tag and installs nothing. The tag comes from the `TAG` note inside `.replaced`. A run that died after moving a build into `.replaced` but before writing that note leaves the note missing: `ti-release` then names the current or previous build whose folder is missing as `probably <tag>`, but only when the unfinished install's record (`releases/installing`) names that tag. When both folders are missing, or there is no such record, it says `not recorded` and guesses nothing, because it cannot tell which one it is. A probable tag is only a hint: stop and check, as the runbook says. `.rescue-<tag>` holds a build that could not be moved back into its own folder; its ALERT names it, it is the only copy so nothing deletes it, and it never blocks a run.

**The engine snapshot.** `.engine-before/` keeps the engine, its `operator`
and BUILD for recovery after a failed `--engine` install. It often holds
the only previous engine on disk. Its `pending` file marks an unfinished
engine install. A retry that needs to replace programs keeps the original
snapshot and says so.

At the start of an `--engine` install or rollback, `ti-release` records
the device and inode of both `.engine-before/` and `.engine-before/initial/`,
the exact `engine-set` record and the SHA-256 of `checksums.txt` in
`initial/`, and the device, inode and SHA-256 of `pending`. It also records
which entries are absent. After the wait for a maintenance window it
checks them again before keeping or replacing the snapshot. If an entry
appears, disappears, becomes a symbolic link or the wrong type, fails
inspection or differs from what was recorded, the run installs nothing
and leaves any `pending` mark in place.

When the installer takes a new snapshot, it tracks the new copy and the
mark it creates. For either a new or an inherited snapshot, it repeats
the checks before removing `pending`, including on a same-tag retry.
A mismatch or failed check leaves the mark in place, and the engine
install is still unfinished. When it comes after a finished install or
rollback, the run first prints its usual summary, then ends with a line
saying the release (or the rollback) `is installed and recorded` but the
pending mark was kept.

If the install or rollback fails, `ti-release` also repeats the checks
at the start of recovery. If that check fails, it prints an `ALERT`,
leaves the engine, `operator` and BUILD as they are and keeps `pending`.
It still tries to put back the kept build's other programs. The final
line names the original failure and says the build `could NOT be put back`.
The dashboard is not restarted during this recovery. Check it as described
under “If a release fails part way” above. If the checks pass there but
fail just before `pending` would be removed at the end of recovery, the
mark is kept, the `ALERT` names the changed path, and the final line
names the original failure and says recovery is unfinished.

Whenever a run sees one of these changes, it names no retry, because the
next run would take the changed entry as its own starting point. Its lines
say `Do not retry` or `before any retry` instead. Run only
`sudo ti-release --status`, then have the owner check `.engine-before/`
against the installed engine before any further `ti-release` run.

Only root can make these substitutions on the server. The checks cover
one invocation. Each use looks up the path again, so a change between
check and use can still go undetected (TOCTOU). A later invocation reads
the identities afresh and cannot detect a substitution between runs.
Both limits remain for follow-up.

Before replacing programs, the installer forces both `.engine-before/`
and `releases/` to disk even if the mark came from an earlier run.
A crash may have left the mark visible before
it reached disk. If the installer cannot confirm the mark or the flush
fails, it leaves `bin/` and the snapshot alone. Check the disk, permissions
and `sudo ti-release --status`. Resolve any malformed entries as in
“Release state” above. Keep `pending` and retry `sudo ti-release --engine <tag>`
at the approved fresh run.

The last file `ti-release` writes in the snapshot is `engine-set`. Its
three lines, in order, are `ti-engine <sha256|absent>`,
`operator <sha256|absent>` and `BUILD <sha256|absent>`. Here `absent`
means the file was not kept. There may have been no engine, no BUILD
or no operator beside the engine. A missing or incomplete `engine-set`
prevents recovery from that snapshot. An absent record or a short,
readable record still permits a fresh install. An `engine-set` containing
a NUL byte or longer than 256 bytes stops the run. A symbolic link, a
non-regular file or a read error at either `engine-set` or `checksums.txt`
also stops the run, even when rolling forward to a good tag. Before
retrying, have the owner restore the real file or, if there is no
`pending` mark, remove the damaged snapshot. With `pending` present,
keep the snapshot and mark. Do not approve a fresh run until the problem
is resolved and the engine install has finished.

If the snapshot lacks `operator`, recovery may need the installed engine's
own copy from a kept build. If the installer finds that copy but cannot
verify it again during restoration, it reports that the engine, operator
and BUILD could not be put back and keeps `pending`. Keep the snapshot
and mark, check the kept build and complete the engine install before
approving a fresh run.

`ti-release` builds the new snapshot in `.engine-before/initial.new`. It checks
the copies against `bin/`, checks the files and `checksums.txt` against
`engine-set`, and forces the copy to disk before replacing `initial`.
`--status` ignores `initial.new`. Which snapshot remains depends on when
the install stopped.

- `bin/ti-engine`, `bin/operator` and `bin/BUILD` must each be absent or a
  regular file. Every `--engine` install, retry and rollback checks them
  before hashing programs, finishing interrupted records or saving the
  hand-installed build as `initial`. It checks again after the maintenance
  wait before copying or replacing programs.
  A link, another file type or an inspection error stops the run. On a
  retry the message names the entry and says `engine install is still
  unfinished`. The original snapshot and `pending` stay in place. Check
  the named entry and its permissions. Replace a link with the verified
  regular file that belongs there, then retry at the approved fresh run.
  Even when the current tag and installed files match, an `--engine`
  retry fetches and verifies the release and shadow replay, reinstalls
  the programs and restarts the dashboard. It keeps the inherited
  snapshot and leaves `pending` in place until the install and final
  flush succeed or recovery successfully restores and flushes the
  engine set. If an interruption or failed flush leaves `.replaced`, keep
  both build folders and have the owner check them before retrying
  (see “Release state”).
- When taking a new snapshot, a bad source or a failed copy, digest,
  record write, check or flush of `initial.new` leaves any old snapshot
  intact and no `pending` mark. The error says `could not keep a copy of
  the installed engine; nothing installed`. A failed snapshot check adds
  the reason. On the first engine install there is no old snapshot.
  With `.engine-before/` present but no complete `initial`, `--status`
  says `engine before last --engine: invalid`. If `.engine-before/` has
  never been created, it says `none`.
- Removing the old `initial` can fail part way. The folder may still exist
  with files missing. `sudo ti-release --status` reports a partial snapshot
  as `engine before last --engine: invalid`, even if its BUILD survived.
- If the lock check between removal and rename fails, the installer leaves
  `initial.new` in place. As with a failed rename, there is no `initial`
  and the same status line says `invalid`.
- Once the rename succeeds, a failure to flush the directory or to write
  or flush `pending` leaves the new snapshot in place. The older snapshot
  is gone. The new one holds the engine still installed in `bin/`, so the
  copy needed for recovery is intact. If an entry appears at `pending`
  before creation, `ti-release` leaves it alone and stops. Have the owner
  inspect the mark and snapshot. If the installer created the mark but
  could not force it to disk, it tries to remove its mark and reports
  `could not mark the engine copy; nothing installed` after cleanup.

None of these failures changes `bin/`. With no `pending` mark, the next
`--engine` run that replaces programs removes any leftover `initial.new`
and takes a new snapshot from `bin/`. **A BUILD tag alone does not prove the snapshot is
usable.** Use `sudo ti-release --status` to check the saved files and
`checksums.txt` against `engine-set`. It shows the saved tag only if that
check passes and BUILD is a valid identity. Status takes no lock. It
checks the digest and identity of the same BUILD bytes it reports, so a
concurrent swap can show the checked tag or `invalid`. If a named pipe
replaces a snapshot file just before status opens it, status reports
`invalid` without waiting for a writer. A symbolic link at `.engine-before`
or `.engine-before/initial` also gives `invalid`.

Before removing `pending`, including during cleanup, `ti-release` also
checks that it still owns the install lock. If another run took over, it leaves
the mark to the new holder. After removal it forces `.engine-before/` to
disk. If removal or that flush fails, **the engine install counts as
unfinished**, even if the mark is gone from `--status`. A crash could
bring it back. Stop and have the owner check the disk, release records
and installed programs before retrying or approving a fresh run.

**What recovery checks.** After the identity checks, recovery checks
`engine-set` and the saved files before validating the contents of
`checksums.txt`. If any check fails, it names the
damage, leaves the installed engine, `operator` and BUILD as they are,
keeps `pending` and says the build `could NOT be put back`.

- The record must be complete, readable and well formed. Each file it
  lists with a digest must be present and match it. A file recorded as
  `absent` must be missing (`holds an operator its engine-set records as
  not kept`). An operator requires an engine (`records an operator but
  no ti-engine`). A symbolic link in place of the record or any of these
  files fails the check (`its ti-engine is a symbolic link, so it cannot
  be checked`).
- `checksums.txt` must be a readable regular file. A link or named pipe
  is refused without opening it. The list must give exactly the recorded
  program digests in order, `ti-engine` then `operator` if kept. A missing
  line or a different digest can give `its engine-set and checksums.txt
  disagree about its operator` or `its ti-engine`. An extra line fails
  even if it gives the correct digest for another program such as
  `ti-reporter`.
- `there was no engine before this install` means the record says
  `ti-engine absent`, the list is empty and the snapshot holds neither
  program. It may hold a BUILD. A nonempty list means damage
  (`has no ti-engine but its checksums.txt is not empty`). With no saved
  engine, recovery can leave the new pair in place. Both installed
  programs must match the target release's checksums and the restored
  `bin/BUILD` must name that release. A hand-installed rollback target
  cannot prove the pair. If the pair is unproved or BUILD is missing,
  invalid or names another build, recovery reports `recovery is unfinished`
  and keeps `pending`. Do not approve a fresh run until
  `sudo ti-release --engine <tag>` completes.

Immediately before restoring files, recovery compares `engine-set` and
`checksums.txt` again with the record and exact list it validated.
If either changed or cannot be checked again, it stops before restoring
any programs and keeps `pending`. Leave the snapshot in place for the
owner to inspect. The dashboard may still be down.

Recovery puts back the exact bytes of a saved BUILD even if the identity
was invalid. A later `--engine` install replaces it. Recovery never removes
the installed `operator` because the record says `absent`. After the restore,
it checks each installed file with a recorded digest again. A mismatch
such as `does not match the operator the engine snapshot ... records`
keeps `pending` and ends with `could NOT be put back`.

A snapshot from an older `ti-release` has no `engine-set`. Recovery refuses
it and `--status` reports `engine before last --engine: invalid` until a
new snapshot replaces it. Never restore by hand from `initial.new` or
from a snapshot without `engine-set`. Roll forward with
`sudo ti-release --engine <tag>` at the approved fresh run. A successful
retry clears `pending` without restoring the old snapshot, provided the
entries checked for identity remain inspectable and unchanged throughout
the retry. The snapshot stays until the next engine install that takes a
new one.

**Finishing an interrupted engine install.** `ti-release --status` checks
the mark before and after reading the program identities. If either check
finds the mark or fails, it says `engine install: UNFINISHED`. The
`operator:` line warns if the checks disagree or fail, or if an unfinished
install's engine, `operator` or BUILD differs from the snapshot or cannot
be compared safely. Links and named pipes on either side count as unsafe.
An installed engine program reached through a link has tag `unknown`,
and a linked BUILD gives `engine: invalid`. BUILD is replaced last,
so `engine:` can still name the old build. Only a completed engine install
or engine recovery clears the mark after programs have moved.

If the run died, follow the runbook’s lock checks and resolve any
`.replaced` alert under “Release state” above. With every engine instance
stopped for the approved fresh run, run `sudo ti-release --engine <tag>`
again with the same tag or another whose shadow replay passed. Running
`ti-release` without `--engine` does not finish it.

Recovery restores the engine, `operator` and BUILD first, even when the
saved folder for the other programs is unavailable. It reports the engine
and programs outcomes separately. It clears `pending` last, after trying
to restore the other programs and checking the dashboard when the
restore succeeds. Use `ti-release --status` to see the
current and previous tags, each program’s tag (“Installing by class” above),
the engine build (`engine:`), the saved engine (`engine before last --engine:`),
an unfinished engine install (`engine install:`), whether `operator` matches
the engine (`operator:`) and any kept copy. It changes nothing. If the tag
folder is occupied, follow “Release state” above. Otherwise use the ALERT
and the runbook’s “Upgrading” section to restore the verified copy to its
vacant name. Finish any interrupted install before rollback.

## Where the configuration lives

In the paths and unit names below, `<instance>` is the engine instance: the
name of its configuration file (`boost`, `trad-ira`, `roth-ira`), as in
`ti-engine@boost`. It is not the account id the `-account` flag takes: the
Boost instance's account id is `joint`.

| File | What it holds | Who writes it |
| --- | --- | --- |
| `/etc/trend-investing/engines/<instance>.env` | the account's label (`TI_ACCOUNT`), its adapter client ID (Boost 11, Traditional IRA 12, Roth IRA 13) and the engine's start mode (`TI_MODE`, `dry-run`) | installed from `deploy/etc/engines/` by `provision.sh services` when there is none, then kept; the shipped one beside it as `<instance>.env.example` |
| `/etc/trend-investing/engines/<instance>.config` | the account's configuration: strategy, account, mode, rule figures, hard limits. Hashed into every run (ADR 0016). All three accounts have templates. Each ships with placeholders (`joint`, `trad-ira`, `roth-ira`; each IRA's birth month `YYYY-MM`), never your account or birth month, which you name on the server. Each IRA reads its own glide anchors and retirement horizon from this file | installed from `deploy/etc/engines/` by `provision.sh services` only when there is none; then yours, kept by every later run (the shipped one goes beside it as `<instance>.config.example`) |
| `/var/lib/trend-investing/engines/<instance>/run.env` | one engine start: `TI_RUN` (the run's name, never reused), `TI_AS_OF` (its first decided session) and `TI_RESTART_ARGS` (empty, `-approval <file>` or `-resume <log>`) | you, before every start (`docs/runbooks/durable-log.md`, "Restarting an engine"; example in `deploy/etc/engines/run.env.example`) |
| `/etc/trend-investing/gateway.env` and `gateway-trad-ira.env` | each Gateway's version and restart times; the IRA's also its port (4003) and display number | `provision.sh services`, rewritten at every run, so an edit there does not last |
| `/etc/trend-investing/gateway-login` | which login the joint Gateway uses, `joint` or `live` ("Where the secrets live", below) | created once; you change it with `sudo ti-gateway-login` |
| `/etc/trend-investing/adapters/boost.json`, `trad-ira.json` and `roth-ira.json` | one adapter's settings: the Gateway's address and port (4002, 4003, 4004), client ID (11, 12, 13), mode and the paper sending switch (`paper_sending_enabled`), timeouts; no account number | created once from `deploy/etc/adapters/` by `provision.sh services`, never overwritten; you edit it for paper |
| `/etc/trend-investing/ibkr-maintenance.json` | IBKR's scheduled interruption windows, read by the adapters, the reporter and the Gateway healer ("The Gateway is logged out", below) | created once by `provision.sh services`, then yours |
| `/etc/trend-investing/reporter.env` | when an operational alert may ring your phone ("The Gateway is logged out", below) and each paper login’s [Flex expiry date](reconciliation.md#flex-token-expiry) | you, by hand; without it the built-in default `session` applies |
| `/etc/trend-investing/memory.env` | the first day of the memory measurement week ("Measuring the server", below) | you, by hand |

**Caution:** `provision.sh services` installs an account's settings file
(`*.env`) and its configuration (`*.config`) only when there is none: one
already there, with a `TI_MODE` you set to `paper` or the account you named,
is kept byte for byte, and the shipped file is put beside it as
`<instance>.env.example` or `<instance>.config.example` to compare. A line the
shipped settings file adds (such as the IRA adapter's `TI_ADAPTER_ACCOUNT_KEY`)
is yours to copy by hand; `docs/runbooks/first-dry-run-day.md`, "The
Traditional IRA", gives the lines (rehearsed by `deploy/rehearse.sh` and
`deploy/rehearsal/test-engine-configs.sh`).

## Where the secrets live

Every secret file is kept on the disk **only encrypted**, as
`/etc/trend-investing/<name>.gpg` (root only, mode 0600), with a passphrase
you chose. The named files on the disk cannot be read without it: not by
someone who gets a copy of the disk or a Lightsail snapshot, and not by the
server itself. That holds for copies taken after the move to encrypted files,
provided swap stays off ("Swap must stay off", below) and no secret is written to the disk
in plain text by hand; on a server that once kept them in plain text, read
"Shredding is not a guarantee" below.
After every boot you type the passphrase once (`sudo ti-unlock`, below), and
the files are decrypted into memory, in `/run/trend-investing/secrets/`
(root only, a separate in-memory file system, gone at the next boot); the
programs are handed their private copies from there.

Why a passphrase, not something automatic: Lightsail has no hardware key
store (TPM), so any key the server could use by itself would have to sit on
the same disk as the files, and a snapshot would carry both.

| File | What it holds | Who reads it |
| --- | --- | --- |
| `ibkr-login-joint.env`, `ibkr-login-trad-ira.env`, `ibkr-login-roth-ira.env`, `ibkr-login-live.env` | one file per IBKR login, holding the IBKR username and password, the trading mode (`paper`, or `live` for the real login), optional second-factor device (`IB Key` for live), and the read-only switch (`TWS_READONLY_API=yes`). Read-only means the Gateway refuses every order from the adapter, paper included; you set it to `no` yourself, as a step of the first-paper-order runbook | a root pre-start stages one login into that Gateway's own runtime directory: the selected one (`joint` or `live`) for `ti-gateway.service`, and always its own account's for `ti-gateway@trad-ira.service`. IBC's settings file is written from it into memory on each start, never to disk beside the code |
| `secrets.env` | `IBKR_ACCOUNT_TRAD_IRA`, `IBKR_ACCOUNT_ROTH_IRA`, `MASSIVE_API_KEY`, `TI_NTFY_TOPIC`, `TI_NTFY_SERVER`, `TI_PUSHOVER_APP_TOKEN`, `TI_PUSHOVER_USER_KEY`, `TI_GITHUB_ISSUES_TOKEN`, `TI_GITHUB_ISSUES_REPO`, `TI_HEARTBEAT_URL`, and the Flex reader's `TI_IBKR_FLEX_TOKEN`, `TI_IBKR_FLEX_QUERY_ID` and `TI_IBKR_FLEX_TRADES_QUERY_ID` | never handed whole to a unit: each is handed a view holding only the keys it reads (below). The engines and the dashboard are given none |
| `accounts/boost.env` | `IBKR_ACCOUNT_BOOST`: the Boost account's number, alone | handed as a private copy to the Boost adapter (`ti-adapter-boost.service`) and to the Boost account's Flex reader (`ti-flex@boost.service`) |
| `accounts/trad-ira.env` | `IBKR_ACCOUNT_TRAD_IRA`: the Traditional IRA's number, alone | handed as a private copy to that account's adapter (`ti-adapter@trad-ira.service`) and its Flex reader (`ti-flex@trad-ira.service`) |
| `accounts/roth-ira.env` | `IBKR_ACCOUNT_ROTH_IRA`: the Roth IRA's number, alone | handed as a private copy to its adapter (`ti-adapter@roth-ira.service`, client ID 13) and Flex reader (`ti-flex@roth-ira.service`) |

The Gateway's non-secret selector is `/etc/trend-investing/gateway-login`:
`joint` or `live`. The IRA logins belong to `ti-gateway@trad-ira.service` and
`ti-gateway@roth-ira.service`; the joint selector refuses them. Provisioning creates it once as
`joint` and never overwrites it. `sudo ti-gateway-login` shows it;
`sudo ti-gateway-login live` selects the real login, which reaches all three
accounts. The selection applies at the Gateway's next start of any kind,
including an owner restart, the healer, `ti-unlock` or a systemd restart.
Select only immediately before a planned restart. For live, restart at once
with `sudo systemctl restart ti-gateway` and switch back to joint afterwards.
The encrypted login must exist before selection. Staging requires live mode
for the live selection and paper mode for every paper selection.
A root pre-start validates the selector and stages only that login as
`login.env` in the Gateway's runtime directory, mode 0600 and owned by
`ti-gateway`. The renderer reads that staged copy. The Gateway's sandbox
makes `/run/trend-investing/secrets` inaccessible, and systemd removes the
runtime directory at stop. While locked, its `secrets.env` assertion refuses
startup. Staging refuses a missing, empty or linked selected login or an
invalid selector with exit 64.

Both staging and rendering refuse a login line with a missing `=` or an
unknown key (exit 64). Staging runs first and names the file and selector
along with the line number and reason, for example
`ibkr-login-joint.env selected by /etc/trend-investing/gateway-login (joint): line 3: not a KEY=value assignment`.
Neither script quotes the line.
Count empty lines and lines starting with `#` when finding the error in
the editor. Both scripts skip those lines.

No owner command is needed for the existing joint file: provisioning renames
`ibkr-login.env.gpg` and any unlocked copy to `ibkr-login-joint.env.gpg` and
`ibkr-login-joint.env`, without a passphrase. `sudo ti-secrets migrate` does
this too and completes partial renames. Both full sets cause a refusal.
Complementary encrypted and on-disk plaintext names require passphrase
verification before completing the rename. The old name is no
longer valid for editing. Optional login files are created on first edit,
after verifying the passphrase against an existing encrypted secret:
`sudo SUDO_EDITOR=nano ti-secrets edit ibkr-login-live.env` (or
`ibkr-login-trad-ira.env`, `ibkr-login-roth-ira.env`). Live starts read-only,
with `TWS_SECOND_FACTOR_DEVICE=IB Key`; never remove the explicit
`TWS_READONLY_API=yes` line from a live file. See the
[login selection runbook](../runbooks/gateway-login.md#login-files-and-selection)
for the exact commands and file mapping.

**Each unit gets only its own keys.** When the secrets are unlocked,
`ti-secrets` writes beside the decrypted `secrets.env` one view of it per
kind of unit, in `/run/trend-investing/secrets/units/` (root only, 0600, in
the same in-memory file system), and each unit is handed its view as its
private credential file (`LoadCredential`), never the whole file:

| View | Handed to | Keys it holds |
| --- | --- | --- |
| `units/data.env` | the data jobs (`ti-data.service`, `ti-data@<account>.service`) | `MASSIVE_API_KEY` |
| `units/flex.env` | the Flex readers (`ti-flex@<account>.service`) | `TI_IBKR_FLEX_TOKEN`, `TI_IBKR_FLEX_QUERY_ID`, `TI_IBKR_FLEX_TRADES_QUERY_ID` (the IRAs read their own from their account file) |
| `units/reporter.env` | the reporter (`ti-reporter@<account>.service`) and the failed-unit page (`ti-unit-failed@`) | the channel and heartbeat settings it reads: `TI_NTFY_*`, `TI_PUSHOVER_*`, `TI_HEARTBEAT_URL`, `TI_HEARTBEAT`, `TI_GITHUB_ISSUES_TOKEN`, `TI_GITHUB_ISSUES_REPO`, `TI_GITHUB_API_*`, and the settings it would also take from the file (`TI_REPORTER_CONFIG`, `TI_ESCALATE_AFTER`, `TI_IBKR_MAINTENANCE_FILE`, `TI_GATEWAY_RESTART_TIME`, `TI_GATEWAY_COLD_RESTART`) |

A line goes into a view unchanged when its key is one of the view's;
comments, blank lines and every other key are left out. A line that is not
`KEY=VALUE` (a space or a colon where the `=` belongs, say, or anything but
one name of letters, digits and underscores before the `=`, so
`export KEY=VALUE` too) stops no unit, but it is reported: the reporter's view keeps every line's number and holds
the word `malformed` in that line's place, none of your text, so every
firing fails with "the secrets file's line N is not KEY=VALUE", where N is
the line in `secrets.env`
([alerts and dashboard](alerts-and-dashboard.md), "What can go wrong"). The
reporter removes the values it holds from what it sends, so it can no longer
recognise another unit's key (the Massive key, the Flex token) by its value:
those programs never print theirs, and addresses and account numbers are
still taken out of a page by their shape. The
views are made at `sudo ti-unlock`, again at every `sudo ti-secrets edit
secrets.env` (quitting without a change too, so a view removed or damaged
since the unlock is made whole again), and by `sudo ti-secrets migrate`
(which `provision.sh services` runs) from an already unlocked copy, asking
for nothing; `sudo ti-secrets lock` removes them with the rest. Each of
these commands first makes every file it will put in the in-memory folder
(the unlocked copies and every view) in full, as a temporary file of its
own; if any one cannot be made, it stops, says "nothing changed", and the
unlocked copies and the views stay exactly as they were. (`migrate` first
renames a legacy `ibkr-login.env` to `ibkr-login-joint.env`, so when it
stops there it says instead that no view was replaced and that rename is
kept.) Only then does it
rename them into place, the views first and the unlocked `secrets.env`
last, so a new unlocked `secrets.env` means its views were already put in
place from it. Each rename is one step, but the renames happen one after
another, not all at once: a crash in the moment between two can leave some
views new and some old. `sudo ti-unlock` again, or the same edit quit
without a change, makes them whole. A unit asserts its view, so while it is
missing systemd refuses the start, as it does while locked. The engines read
no secret and are handed none; they still wait for the unlock. A new key a
program reads must be added to its view in `deploy/secrets.sh`
(`view_keys`). `deploy/rehearsal/test_unit_secrets.py` reads the data job's,
the Flex reader's and the reporter's code and fails until every setting's
name written out there (upper case, with an underscore) is either in the
view or listed in the test as not coming from this file; a name built from
parts it cannot see.

An existing server's `secrets.env` keeps the layout it was provisioned with, because provisioning never overwrites it, so the owner may tidy it by hand to match `deploy/etc/secrets.env.example`.

What each program actually reads today:

- `ti-data` reads **only** `MASSIVE_API_KEY` from that file.
- Each account's Flex reader reads that account's number from its own
  account file (`accounts/<account>.env`), and no other account's. No
  program reads the `IBKR_ACCOUNT_TRAD_IRA` or `IBKR_ACCOUNT_ROTH_IRA` lines
  of `secrets.env`. The Boost adapter reads `IBKR_ACCOUNT_BOOST` from its own
  file and from no other. The account an engine trades is the `account_id`
  in its configuration file.
- The reporter reads `TI_NTFY_TOPIC`, `TI_NTFY_SERVER` (your own server's
  URL, which `provision.sh ntfy` prints; empty means the public ntfy.sh relay,
  which never gets the daily summary), `TI_PUSHOVER_APP_TOKEN` and
  `TI_PUSHOVER_USER_KEY` from that file
  (`-secrets-file`), through its unit's credential. While one of them is empty the
  reporter sets that channel aside (ntfy for the topic, Pushover for the token
  or the user key) and says so in its output; the other channels still
  deliver, including the GitHub issues, and its unit exits non-zero, so it
  shows as failed. Fill them in with `sudo ti-secrets edit secrets.env`; the
  next firing uses them. Every instance reads `TI_HEARTBEAT_URL` from its
  private credential, the address of your check at the outside heartbeat service;
  only Boost pings it. The `trad-ira` and `roth-ira` instance drop-ins separately
  set `TI_HEARTBEAT=off`. The URL is optional for the run, but without
  it nothing outside the server notices the server dying
  ("The outside heartbeat", below).
- The reporter's `github-issues` channel reads `TI_GITHUB_ISSUES_TOKEN`, a
  fine-grained token with **Issues read and write on the one repository and
  no other permission**, and `TI_GITHUB_ISSUES_REPO`, that repository as
  `owner/name`. The reporter's unit and the failed-unit hook both name
  `github-issues` in `-channel`, beside `ntfy` and `pushover`, so nothing is
  edited on the server to turn it on. While either value is empty the channel
  is set aside: the run says "the github-issues channel needs
  TI_GITHUB_ISSUES_TOKEN" (or "... TI_GITHUB_ISSUES_REPO as owner/name"), ntfy
  and Pushover still deliver, and the unit exits non-zero, so a server
  without the alerts repository shows as failed until you fill both in. Fill
  them in before installing the unit files on a running server: until then
  every firing fails, sends no heartbeat ping (Healthchecks pages) and the
  failed-unit page repeats hourly. The
  daily summary never goes to this channel. How to create and rotate the
  token:
  [alerts and dashboard](alerts-and-dashboard.md), "Alerts as GitHub Issues".

Never paste a secret into an issue, a pull request, a chat with an agent or
a command line.

**Editing a file:** `sudo ti-secrets edit secrets.env` (or any login file above,
`accounts/boost.env`, `accounts/trad-ira.env`, `accounts/roth-ira.env`). It
asks for the passphrase, decrypts the file into memory, opens it in the
editor, and when you save and quit encrypts it again (the old encrypted file
is replaced only once the new one is checked), updates the unlocked copy if
the secrets are unlocked, and removes the plain text. Each unit reads the new
value at its next start: the reporter at its next firing, the Gateway after
`sudo systemctl restart ti-gateway`. A wrong passphrase writes nothing, and
quitting without a change writes nothing for an existing file. Closing an
unchanged first-edit template creates nothing. Save an actual change to
create an optional login. Quitting without a change while the secrets are
unlocked still makes the file's unlocked copy (and, for `secrets.env`,
every unit's view) again from the encrypted file, so one that differs from
it or is missing is repaired. `sudo ti-secrets
status` lists each file as encrypted or not and unlocked or locked, and shows
no secret.

The editor is `$SUDO_EDITOR`, `$VISUAL` or `$EDITOR` if you set one, else
Ubuntu's `editor` (nano, unless you chose another), `nano` or `vi`. It runs
with its home and temporary folder in the in-memory folder, so the swap,
backup and history files an editor keeps are in memory and removed with the
plain text. vim (and vi, nvim) is also given `-n` (no swap file), no viminfo,
and that folder as its `directory`, `backupdir` and `undodir`; nano keeps no
backup unless told to (`-B`, or `set backup` in a nanorc file), so it is given
`--ignorercfiles`, which keeps any nanorc from turning backups or history on.
Another editor is safe only if it keeps its files in its home
folder, its temporary folder or beside the file: do not point it at a folder
of your own for backups. Core dumps are off for the command and the editor.

If an edit is cut short after the new encrypted file is written (a crash, a
lost connection), the file's unlocked copy (and, for `secrets.env`, the
units' views) is missing, never the old value: its units refuse to start
until `sudo ti-unlock`, or the same edit quit without a change, makes it
again. An edit whose new unlocked copy or view cannot be made in memory
stops before the encrypted file is replaced, and says nothing changed. If a command is killed before it cleans
up, it can leave an encrypted temporary file beside the file, named
`.<name>.gpg.tmp.` and six characters (for example
`/etc/trend-investing/.secrets.env.gpg.tmp.Ab12Cd`): the next `ti-secrets`
or `ti-unlock` removes it and names it, and `sudo ti-secrets passphrase`
refuses while one is still there, so no copy under an old passphrase
outlives a change. A command killed before its cleanup can also leave, in
memory, a plain-text file named `.<name>.new.` and six characters (for example
`/run/trend-investing/secrets/units/.data.env.new.Ab12Cd`), or a work folder
named `.work.` and six characters (for example
`/run/trend-investing/secrets/.work.Ab12Cd`, which can hold the decrypted text
of every secret, or the file being edited). The next `ti-secrets` or
`ti-unlock` removes those too and names each, without printing what it held.
If the secrets folder, or its `accounts` or `units` folder, is a link, it
sweeps nothing through that link and says so. Only one `ti-secrets` or `ti-unlock` runs
at a time; a second says "another ti-secrets or ti-unlock is running" and
changes nothing (an edit holds that lock until you quit the editor).

## Unlocking the secrets after a boot

**After every reboot, run `sudo ti-unlock` and type the passphrase.** It
decrypts every secret file into memory and then starts the joint Gateway
(`ti-gateway`): if it sends an IBKR Mobile prompt, approve it on your phone.
It does not start the Traditional IRA's: run `sudo systemctl start
ti-gateway@trad-ira` yourself. A wrong passphrase
unlocks nothing and changes nothing; just run it again.

**If you forget to unlock:** every unit that needs a secret refuses to start:
`sudo systemctl start <unit>` says "Assertion failed on job for <unit>", and
`journalctl -u <unit>` says "Starting requested but asserts failed" (the
unit asserts its decrypted file, `AssertPathExists=/run/trend-investing/secrets/...`,
which `systemctl cat <unit>` shows). Both Gateways stay down; the engines and the adapters cannot be
started; the data job and the Flex reader skip their firings. The reporter
cannot run either, so it cannot page you itself, but its pings to the outside
heartbeat stop, and about 20 minutes after the boot Healthchecks pages you
through Pushover ("The outside heartbeat", below). Unlock, and the next
firing of each timer runs normally; the data job's next firing catches up
every session it missed.

**Changing the passphrase:** `sudo ti-secrets passphrase`. It asks for the
current one, then the new one twice (at least 12 characters). A new
passphrase the same as the current one is refused before anything is
written ("the new passphrase is the same as the old one; nothing
changed"), since the old one would still open every file; the same holds for
`--resume` below. It writes a new
copy of every file under the new passphrase and checks each by decrypting
it, and only then renames them over the old files, one after another. The
old passphrase then opens nothing. A journal,
`/etc/trend-investing/.passphrase-change` (file names only, no secret),
records each step.

**If a passphrase change is cut short** (a crash or a lost connection during
the renames), some files are under the old passphrase and some under the
new. `ti-unlock`, `edit` and `migrate` then refuse, and `status` says so. Run
`sudo ti-secrets passphrase --resume`: it asks for the old passphrase, then
the new one twice, opens each file with whichever it is under, and finishes
the change, so every file is under the new one. A change that stops with an
error while the new copies are being written and checked has renamed no file
and removes its journal. From the moment the renames begin the journal
stays, even before the first file is renamed; and a change stopped abruptly
(a crash, a power loss, the command killed) can leave the journal at any
point, before any rename included. Whenever the journal is there, run
`--resume`.

**Never lose the passphrase.** It is stored nowhere, on the server or
anywhere else, and there is no recovery: without it the encrypted files can
never be read, and you would have to fill every secret in again (the IBKR
login, the account numbers, the Massive key, the alert keys, the Flex token).
Keep it in your password manager, and never put it in a file, a command line,
an issue or a chat.

`sudo ti-secrets lock` removes the decrypted copies without a reboot; a
program already running keeps the copy it was handed until it stops.

**Moving from the earlier plain-text files.** `sudo deploy/provision.sh
services` finds any secret file still in plain text, encrypts it, checks the
encrypted copy decrypts to the same text, and only then shreds the plain
text. The first time, it asks you to choose the passphrase. If a plain-text
file and its encrypted copy are both there and differ (a migration cut
short, or a file put back by hand), it stops and changes nothing: `sudo
ti-secrets diff <name>` shows how they differ, then keep the right one as
the message says and run it again. It prints both, secrets included, so it
refuses unless its output is the terminal (not redirected to a file and not
piped). It exits as `diff` does: 0 when they are the same, 1 when they
differ, and 2 or more when the comparison itself failed, which it says.

**Shredding is not a guarantee.** On a journaling file system (Ubuntu's
ext4) on a cloud volume, which is SSD and copy-on-write storage underneath,
`shred` may overwrite new blocks while the old ones, holding the plain text,
stay on the volume, and so in every later snapshot of it. The real
protection is that, after the migration, plain text never touches the disk
again: it lives only in memory. So, **on a server provisioned before the
secrets were encrypted** (one whose secret files were once on its disk in
plain text), delete every Lightsail snapshot taken before the migration,
since they hold the plain text, and rotate the secrets that were on the disk
in plain text (the IBKR password, the Massive key, the Pushover token and user key,
the GitHub token, any old PagerDuty routing key, the Flex token), since anyone who later gets the
volume or a snapshot of it may read the old values. A server provisioned
after this change never had them in plain text and needs neither step.

**Swap must stay off.** The in-memory folder is mounted `noswap` (Ubuntu
24.04's kernel has it), so the decrypted files are never paged to disk; if
that mount fails, nothing is decrypted. But the passphrase and the plain
text also pass through the memory of `ti-secrets`, gpg and the editor, which
the kernel can page to a swap file or partition on the disk. So while any
swap is on, `ti-unlock` and `ti-secrets unlock`, `edit`, `passphrase`,
`migrate` and `diff` refuse before they ask for the passphrase, name the
swap and change nothing (`status` and `lock` still run). A Lightsail Ubuntu
instance has no swap unless you add some.

To check: `swapon --show` prints nothing when swap is off (or `cat
/proc/swaps` lists only its heading line). To turn it off: `sudo swapoff
-a`, then remove the swap line from `/etc/fstab` (on Ubuntu often
`/swap.img none swap sw 0 0`) so it stays off after a reboot, and remove the
file (`sudo rm /swap.img`), which can hold pages from before. If
`/proc/swaps` cannot be read, the same commands refuse too.



## Your own ntfy server

The daily summary carries your balances, so it goes to a push server that
only you can reach: ntfy, running on the Lightsail box, listening only on the
server's Tailscale address. Pushover never gets the summary (a page means an
incident), and the public ntfy.sh relay never does either, because anyone who
learns a topic name can read it there. Incident alerts also go to this server
when `ntfy` is in the reporter's channels.

**Setting it up (once, after Tailscale works):**

1. On the server: `sudo deploy/provision.sh ntfy`. It downloads the pinned
   ntfy release, checks its SHA-256 and stops on a mismatch, installs it,
   makes the `ti-ntfy` user, writes `/etc/ntfy/server.yml` so the server
   listens on this machine's Tailscale address only (it refuses any address
   outside Tailscale's `100.64.0.0/10`, so a slip cannot open it to the
   internet), then enables and starts `ti-ntfy.service`. If Tailscale is not
   signed in yet it installs the program, says it is waiting, and writes
   nothing else: sign in (`sudo tailscale up --ssh`) and run it again.
2. It prints the line for the secrets file, `TI_NTFY_SERVER=http://100.x.y.z:2586`.
   Put that line in `secrets.env` (`sudo ti-secrets edit secrets.env`), with an
   unguessable `TI_NTFY_TOPIC=` beside it. The topic is the only secret the
   server uses: the server asks for no sign-in, because nothing but your own
   tailnet reaches it.
3. On your phone: install Tailscale, sign in to the same tailnet, and keep it
   **on all the time**: on an iPhone, turn on "VPN On Demand" in the
   Tailscale app's settings; on Android, turn on "Always-on VPN" for Tailscale
   in the system's VPN settings. The phone fetches every message from your
   server over Tailscale, so with Tailscale off it shows nothing new from
   this server, the daily summary included.
4. In the ntfy app, subscribe to that topic on that server (the app's "use
   another server" option, with the same URL). On an iPhone, also set the
   app's Default Server to that same exact URL: ntfy delivers only when the
   two match.
5. **Test a delivery end to end** before you rely on it. In the ntfy app,
   also subscribe to a throwaway topic on the same server, say `check-1234`
   (not your secret topic). On the server run
   `curl -d "test from the server" http://100.x.y.z:2586/check-1234` with your
   server's address. The phone must show the notification within a few
   seconds, with the phone locked and on mobile data. Then unsubscribe from
   the throwaway topic. If nothing arrives, see "What can go wrong" below.

How the phone is woken. The iOS ntfy app cannot keep a connection open to
your server in the background, so `provision.sh ntfy` sets the server's
`upstream-base-url` to `https://ntfy.sh`: for each message your server asks
ntfy.sh to wake the app. That request carries only the message's ID and a
scrambled (SHA-256) form of the topic's address: **never the message, its
title or the topic's name**. The woken app then fetches the message itself
from your server over Tailscale. The server still listens on the tailnet
only; nothing reaches it from the internet. (Android's app keeps its own
connection and does not need the upstream.)

The next reporter firing (within 5 minutes) sends the day's summary once the
log records that day's session closed. A message the server has taken counts
as delivered to the reporter: whether the phone then shows it depends on the
phone keeping Tailscale on (step 3).

Checking it: `systemctl status ti-ntfy`, and `journalctl -u ti-ntfy`. The
server keeps messages for 12 hours, so a phone that was off the tailnet for a
few hours fetches what it missed when it returns; one off for longer misses
the messages older than 12 hours. Incident alerts go to Pushover as well, so
they do not depend on this server. It keeps nothing else and holds no
account.

**Without it** the daily summary is not sent, and the reporter says so once,
as a routine message on the incident channels and in its output; incident
alerts are unaffected. Read the summary on the dashboard
meanwhile ([alerts and dashboard](alerts-and-dashboard.md), "Where alerts
go").

## The pager

Urgent alerts reach your phone through Pushover. It is a one-time purchase of
the Pushover app (no subscription), and an **emergency** message, which is
what every page is sent as, rings again every 60 seconds until you
acknowledge it in the app or 30 minutes pass. It replaced PagerDuty, whose
sign-up refuses personal email addresses. The reporter no longer has a
`pagerduty` channel, and a `TI_PAGERDUTY_ROUTING_KEY` line left in
`secrets.env` is not used: delete it. What is sent, and the rules for repeats, are in [alerts and dashboard](alerts-and-dashboard.md),
"Where alerts go".

**Set it up (once) [OWNER]:**

1. Sign up at pushover.net and install the Pushover app on your iPhone (the
   purchase is made in the app, after its free trial). Log in to it.
2. On the iPhone, when the app or iOS asks whether Pushover may send
   **Critical Alerts**, allow it. A critical alert sounds even when the phone is
   silenced or on Do Not Disturb, which is what an emergency page needs; in
   Settings, Notifications, Pushover, confirm that Critical Alerts is on.
3. On pushover.net, open **Create an Application/API Token**, name the
   application **Trend server**, and create it. Its **API Token** is
   `TI_PUSHOVER_APP_TOKEN`.
4. On the pushover.net dashboard, copy **Your User Key**. It is
   `TI_PUSHOVER_USER_KEY`.
5. Put both on the server: `sudo ti-secrets edit secrets.env`, as the lines
   `TI_PUSHOVER_APP_TOKEN=<the token>` and `TI_PUSHOVER_USER_KEY=<the key>`.
   They are secrets: they are never printed or logged. The next firing uses them;
   until both are filled the reporter sets the Pushover channel aside and says
   so, ntfy and the GitHub issues still deliver, and its unit exits non-zero.
6. Test a page. This sends one emergency message that rings for a minute,
   reading the two values from the unlocked file without printing them:

   ```
   sudo sh -c 'f=/run/trend-investing/secrets/secrets.env; t=$(sed -n "s/^TI_PUSHOVER_APP_TOKEN=//p" $f); u=$(sed -n "s/^TI_PUSHOVER_USER_KEY=//p" $f); printf "token=%s&user=%s&priority=2&retry=30&expire=60&title=Trend+server+test&message=A+test+page" "$t" "$u" | curl -sS --data @- https://api.pushover.net/1/messages.json'
   ```

   Pushover answers `{"status":1,...}`. Your phone should ring; acknowledge it
   in the app. If it answers `"status":0`, read its `errors`: the token or the
   user key is wrong.

A page that is not acknowledged on the phone is not the same as one the
journal records as acknowledged: acknowledging in the Pushover app silences that
message only, and the reporter sends the next one at its repeat interval until
the acknowledgement is recorded ([operator](operator.md), "Acknowledging an
alert").

## The reporter before the first run

(The data job, `ti-data`, waits the same way: with no `run.env`, no run log
in the engine's folder and no run stream folder in its own output, its firing logs `ti-data: waiting for the account's
first run` and succeeds, writing nothing and sending no heartbeat of its own.
With either present, a missing or empty `run.env` is a refusal and the unit
fails.)

On a freshly provisioned server no engine has been started, so there is no
`run.env` and no log to report on. The reporter's firing does not fail then:
it logs one line, `reporter: waiting for the account's first run: ... run.env
is missing or empty (start the engine once)`, and skips only the reading of the
log: there is none. Everything else runs as on any firing. The channels'
secrets are checked, so an empty one is set aside, named and fails the unit;
the trading units are checked, and a failed one is paged and holds back the
heartbeat; the host's clock is checked; and an earlier failure page of the
reporter's own is resolved. When nothing is wrong it pings the outside
heartbeat ("The outside heartbeat", below), because the reporter is alive and
the server is up; there is simply nothing to report yet, and a check that went
down here would page you for a server that is well.
The timer keeps firing every 5 minutes; the first firing after you write
`run.env` (`docs/runbooks/durable-log.md`, "Restarting an engine") reads the
engine's log as usual.

From then on a `run.env` that names a log that is missing or unreadable is a
fault as before: the firing fails, the failure is paged, and no heartbeat is
sent. A `run.env` that exists but cannot be read, is not a regular file or is
over 64 KiB is also a fault, and so is a link to nothing: only a path with nothing at it counts as missing.

The wait is for an account that has never run, and only for that. The reporter
keeps its own record of a run: the first time it reads a journal named by
`run.env` it writes a small marker file, `<account>.ran` (`boost.ran`), in
`/var/lib/trend-investing/reports`, beside its state file, and the program never
removes it. If `run.env` is missing or empty and any sign of a run exists (that
marker, or a `.log` file in the engine's folder), or the engine's folder exists
but cannot be listed, the firing sends an urgent alert, "the run's settings
file is missing", fails, and sends no heartbeat ping. A stray `.log` file that
is later deleted leaves nothing behind: the next firing waits again. The
firing waits only when there is no marker and the engine's folder either does
not exist or exists, can be listed and holds no `.log` file; anything else is
the alert. The reporter needs `-account` whenever `-run-env` is given and
refuses to start without it (the shipped unit passes it). An account that ran
before the marker existed gets its marker at its next firing that reads its
journal, and its `.log` file covers it until then. The data job refuses when a `.log` file is in the engine's folder or the
job's own output already holds a run's stream folder
(`/var/lib/trend-investing/data/streams/boost/<run>`); it does not read the
reporter's marker. Restore `run.env` as the runbook describes
(`docs/runbooks/durable-log.md`, "Restarting an engine"). The secrets
must still be unlocked and filled in: a firing without its secrets file fails
and sends no ping.

## The outside heartbeat

A reporter on the server cannot page you that the server died, so the
Boost reporter also pings an outside service, Healthchecks, at the end of every
firing that finishes without a fault (every 5 minutes, around the clock),
including the firings that wait for the account's first run. The
service pages you through Pushover when the pings stop. You decided this is
required before paper trading.

What is sent: an empty request to your check's address, with nothing in it:
no balance, account number, alert text or secret. The address is the check's
key, so it lives in `secrets.env` as `TI_HEARTBEAT_URL` and is never
printed or logged. A ping that fails never fails the reporter's run: the
reporter logs one line ("the heartbeat ping was not sent: ...", without the
address) and pings again at the next firing. No ping is sent for a firing that
failed, so a reporter that cannot deliver, or cannot read the log, also goes
quiet and is noticed from outside; nor for a firing that found the engine or
the adapter failed, even when its page was delivered, unless a maintenance
window holds that failure (only an operational one can be held), so a trading
unit left failed for 20 minutes also takes the check down. Another open
capital-safety alert, such as a Halted account, does not by itself stop the
ping yet.

The ping also needs a fresh, passing clock check: the firing reads the host's
clock record (`host-clock.json`) under its lock, waiting up to 50 seconds for
another reporter's check to finish, and sends no ping when the last check
failed, is 150 seconds old or more, is dated ahead of now, counts failures, or
the record is missing, unreadable or not in the reporter's layout. Such a
firing logs `reporter: heartbeat withheld: <reason> (the next firing tries
again)` and still succeeds, unless the firing's own clock step already failed
it (a record it cannot parse or write, a lock it cannot open, a failed resolve
of the clock alert), which fails the firing before the ping as it always has;
a fault that persists takes the check down
([alerts and dashboard](alerts-and-dashboard.md), "The clock at the ping",
under "Maintenance windows", has the reasons and the known limits). Just
before the ping, a firing with trading units also makes up to 10
non-blocking tries, 500 milliseconds apart and holding nothing between them,
at the unit-failure record's lock and withholds the ping, with one such
line, when the lock is busy at all 10 tries, replaced or cannot be taken, the
record cannot be read or went missing during the firing, a unit it sampled
healthy has a failure recorded during the firing, or a failed trading unit's
maintenance hold did not stand at the ping
([alerts and dashboard](alerts-and-dashboard.md), "The unit record at the
ping" and "The outside heartbeat").

Only `ti-reporter@boost` pings this check. The reporter reads
`TI_HEARTBEAT_URL` from the private credential file (`%d/secrets`), never
prints it, and needs no Boost drop-in. Provisioning writes both
`ti-reporter@trad-ira.service.d/heartbeat.conf` and
`ti-reporter@roth-ira.service.d/heartbeat.conf`, each with
`Environment=TI_HEARTBEAT=off`: a second pinger would mask the loss of the
first. This switch suppresses the ping even with a URL in the credential.
The instance logs `reporter: heartbeat: not this instance` once per firing,
as information, never an alert. The stop-Boost-timer drill below therefore
still pages even while the IRA reporter is healthy.

**Set it up (once) [OWNER]:**

1. Sign up at healthchecks.io. The free plan is enough for one check.
2. Add a check named `trend-investing-reporter` with a **period of 5
   minutes** (the reporter's timer) and a **grace time of 15 minutes**, so
   the check is down 20 minutes after the last ping: one or two firings in
   a row without a ping do not page you, and a third in a row can, since the
   fourth firing's ping lands at about the 20-minute deadline.
3. Copy the check's ping address (`https://hc-ping.com/<uuid>`) and put it on the
   server: `sudo ti-secrets edit secrets.env`, as the line
   `TI_HEARTBEAT_URL=<the address>`. The next firing uses it.
4. In Healthchecks, under Integrations, add **Pushover** (it sends you to
   Pushover to authorise Healthchecks for your account). Set the priority for
   **"down" to Emergency**, so the page rings until you acknowledge it, and
   leave the "up" priority at a normal one. Tick the integration on the check,
   and use its test button once to hear the page.
5. Test it: `sudo systemctl stop ti-reporter@boost.timer`. After about
   20 minutes (the 5-minute period plus the 15 minutes' grace) Pushover
   pages you that the check is down. Then `sudo systemctl start
   ti-reporter@boost.timer`: the next firing pings and the check recovers.

How to tell it from an engine alert: a heartbeat page comes from
Healthchecks, names your check, and says nothing about an account or an
engine. It means Healthchecks received no ping for 20 minutes, for one of
six reasons: the server is down or unreachable, the timer is stopped, every
firing is failing, the engine or the adapter has been failed for 20 minutes (a
firing that finds a trading unit failed sends no ping, even when it delivered
everything, unless a maintenance window holds that operational failure),
every firing withheld the ping for its clock evidence, or every firing
withheld the ping for the unit record. The last three leave the firings
succeeding. A failed unit is the likeliest: one stopped engine
gives you two pages for one fault, first `<host>: <unit> failed` from the
reporter, then, 20 minutes later, this one from Healthchecks. Act on the unit
page ("A failed unit" below); the Healthchecks page clears by itself at the
first clean firing after the unit is running again. If you have no unit page,
check the server, the timer and the reporter's firings (`journalctl -u
ti-reporter@boost`). A journal with `reporter: heartbeat withheld: <reason>`
at each firing is the clock gate or the unit record's check: the reason says
what the clock record lacked (alerts-and-dashboard.md, "The clock at the
ping") or what the unit-failure record showed (alerts-and-dashboard.md, "The
unit record at the ping"), and "The clock" below has the check and how to run
it by hand. Every page the reporter itself sends
names an account or a unit.

## Where the records live

| Folder | What is in it |
| --- | --- |
| `/var/lib/trend-investing/data/` | the data step's recordings (never overwritten), `streams/<instance>/<TI_RUN>/` (each engine's daily input files) and, when you need it, `quarantine/` |
| `/var/lib/trend-investing/engines/<instance>/` | each run's durable log (`<TI_RUN>.log`) and end-of-run journal (`<TI_RUN>.journal`), `run.env`, your approval files, `quarantine/` for a log set aside, `operator/`, the operator inbox the provisioner creates (`ti-operator:ti-trader`, `0750`; [operator](operator.md), "Who can write an instruction"), and `operator-notes/`, the engine's own notes on it |
| `/var/lib/trend-investing/reports/` | the reporters' records (the only folder their units may write): each account's state, `<instance>.reporter.json`, and its `<instance>.ran` marker; the clock's and the Gateways' (`host-clock.json`, `host-gateway.json`, `host-gateway-trad-ira.json`); and the failed units' (`unit-failures.json`) |
| `/var/lib/trend-investing/flex/<instance>/` | the Flex reader's ledgers and status: the deposits and withdrawals (`cash-movements.jsonl`), the costs and the executions proof (`executions.json`) |
| `/var/lib/trend-investing/memory/` | the memory samples and the CPU steal check's saved readings (`cpu-steal.json`) |
| `/var/lib/trend-investing/adapters/<instance>/` | the adapter's pending file (`pending.json`) and the files beside it (the only folder its unit may write). `provision.sh services` creates it with `install -d`, owner and group `ti-trader:ti-trader` and mode `0750`, and runs the same command on every later run. If you find another owner or mode there, stop the adapter and ask the developer before changing it |
| `/var/lib/ti-gateway/`, `/var/log/ti-gateway/` | the joint Gateway's own files, with the application both Gateways run, and IBC's log |
| `/var/lib/ti-gateway-trad-ira/`, `/var/log/ti-gateway-trad-ira/` | the same for the Traditional IRA's Gateway |
| `/var/lib/ti-gateway-heal/` | the Gateway healer's record of its last restart (root only) |
| `/opt/trend-investing/bin/` | the installed programs: the eight Go programs `ti-engine`, `ti-reporter`, `ti-dashboard`, `operator`, `journal-query`, `universe-rank`, `ti-gateway-start` and `ti-gateway-heal` (from a release, or `deploy/build-engine.sh`) and `ti-data` (from `deploy/build-data.sh`). `operator` and `journal-query` are linked into `/usr/local/bin` |
| `/opt/trend-investing/adapter/`, `/opt/trend-investing/adapter-venv/`, `/opt/trend-investing/twsapi/` | the adapter's code (`provision.sh adapter`), its Python environment and IBKR's TWS API with its install record (`provision.sh twsapi`) |

The logs are the evidence: never edit or delete one (ADR 0018). An IRA's
configuration holds your birth month, and the first record of every IRA log
repeats it, so IRA logs stay on the server and are never committed.

## Who can read what a unit writes

Every `ti-*` service sets `UMask=`, so what it writes is never readable by
other users of the server (or of the Mac mini's container). The `ti-trader` units (the engines, the adapters,
the data jobs, the Flex readers, the reporter, the failed-unit page, the
dashboard, the memory sampler and the CPU steal check) and the Gateways use `0027`: a file they
make is the owner's to write and its group's to read (the units that read
each other's logs share `ti-trader`, and `ti-operator` is in that group),
and no one else's. `ti-ntfy`, the port guard, the Gateway healer, the
network watchdog and the Mac mini's clock check use `0077`: no one else reads what they write. Files made before this setting
keep their modes; it applies to files made from the next start on. To read
a record by hand, use `sudo` (for example `sudo -u ti-trader`).

## Automatic security updates

Ubuntu installs security updates by itself each night and never reboots for
them. After an update, Ubuntu's `needrestart` normally restarts any service
still using the old library. It is set never to restart the trading units
(everything named `ti-…`) on its own; if you run `apt upgrade` yourself, it
lists them unticked, and you leave them so: on 2026-11-05 at 01:31 ET it restarted the
Gateway, which logged back in two minutes later, but a Gateway restart can
need your phone. The trading units take the updated library at their next
nightly or owner-run restart. The rule is
`/etc/needrestart/conf.d/50-trend-investing.conf`, written by
`provision.sh base`.

## Backups

**Automatic Lightsail snapshots are on**: one a day, kept by Lightsail. They
are set in the Lightsail console, not by anything in `deploy/`, and they do
not carry over to a new instance, so turn them on again after any move
("Moving the server to a bigger plan", below). A snapshot can be up to a day
old, and restoring one brings the server back as if after a power cut at the
moment it was taken: every engine's next start is a fresh run you approve
([restart](restart.md)), and anything recorded since the snapshot is gone.
Where another chapter says "restore it from the backup" (for a recording or
a data file), that is what it means today.

**Not built yet**: the nightly copy of the logs and journals off the server
that plan section 7 describes. The gap is tracked in the open issue on server
secrets per unit, IBC trusted IPs, UMask and backups; of those, only the
backups remain.

## Memory

The server has 4 GB and no swap by design (2 GB until 2026-12-10), shared by the IB Gateways (the
largest), the dashboard, the engines, the adapters and the batch jobs (the
data job, Flex, the reporter and the memory sampler). The 2 GB plan proved
too small: on 2026-12-08 a fresh run's IRA warm-up delivery beside the two
Gateways ran the server out of memory, and the kernel killed the IRA's
reporter again and again. So you moved it to the 4 GB plan ("Moving the
server to a bigger plan", below).

**The data job's real peak.** On synthetic sessions of 10,000 instruments
Boost's data job measured a small, flat peak ([market data](market-data.md),
"Memory the data job needs"). The real server said otherwise: on 2026-12-01
the Traditional IRA's daily data run (`ti-data@trad-ira`) peaked at **477 MB**,
a no-op rerun of Boost's data job was killed at about 440 MB, and the kernel
killed a Gateway twice while they ran. The cause was the split and dividend
recordings: each holds the whole market's actions (the two-year dividends
recording here is 96,151,003 bytes), and the job read each one whole. It now
reads them a row at a time, keeping only its own instruments' actions, so
their size no longer moves the peak. Measured on 150,000 synthetic rows of
them, a no-op rerun of the Boost job peaks at 53 MB and an IRA's momentum
stream at 93 MB whole-process at the real market's size (326 MB and 335 MB
when each recording was read whole), inside the data job's 100 MB budget.
Each firing now reads the action recordings three times over, so it takes
longer than before. Do not give the data job a `MemoryMax` cap until the
server's own figures (`ti-memory`, and each run's "memory peak" line in the
journal) show the new peak: a cap below its real peak would kill every run.

**Who the kernel kills first.** With no swap, when memory runs out the
kernel's out-of-memory killer ends one process to free memory. It picks the
process with the highest score: roughly its share of memory, plus the unit's
`OOMScoreAdjust` (from -1000, never kill, to 1000, kill first). The units set
it so the kernel takes the least harmful victim:

| Units | `OOMScoreAdjust` | Why |
| --- | --- | --- |
| `ti-data`, `ti-data@`, `ti-flex@`, `ti-reporter@`, `ti-memory`, `ti-cpu-steal` | 1000 | Batch jobs: killed first. A killed run fails visibly (its unit's failure pages) and the next firing or a manual start repeats it; nothing live is lost. |
| `ti-engine@`, `ti-adapter-boost`, `ti-adapter@` | -500 | Protected, but below the Gateways. They are small, so a moderate value already puts them far behind the batch jobs and the dashboard. They stay killable before a Gateway because the Gateway is the one that is hard to bring back: it needs a fresh login and may wait for the phone approval, while an engine or adapter does not restart by itself but is started again with one `systemctl start`, with no login, and the engine resumes from its journal. |
| `ti-gateway`, `ti-gateway@` | -900 | Killed last. Not -1000: if the Gateway itself ran away, the kernel must still be able to stop it rather than freeze the server. |

Everything else (the dashboard, ntfy, tailscaled, sshd, journald) keeps the
default 0, between the batch jobs and the trading units. So if the Gateways
themselves fill memory, these go before a Gateway: systemd starts them again,
but losing tailscaled or sshd can cut your way into the server for a moment
while trading continues. The Gateways take their -900 only when systemd starts
them; IBC's nightly in-process restart keeps whatever value they started with. A child process
inherits its unit's value, so the Gateway's Java process carries -900. Inside
the Mac mini's rehearsal container systemd may lack the right to lower a
score; it then skips the setting silently and the unit still starts.

To check a running unit's score: `cat /proc/$(systemctl show -p MainPID
--value ti-gateway)/oom_score_adj`. To see who was killed:
`journalctl -k | grep -i "out of memory"`. If a job is ever killed for memory
anyway, pause that account's Gateway and the dashboard around the warm-up
(Boost: `ti-gateway`; Traditional IRA: `ti-gateway@trad-ira`):
`sudo systemctl stop ti-gateway@trad-ira ti-dashboard`, run the warm-up, then
`sudo systemctl start ti-gateway@trad-ira ti-dashboard` (the Gateway logs in
again and may ask for the phone approval).

## Moving the server to a bigger plan

Lightsail cannot resize an instance in place: you move to a bigger plan by
making a new instance from a snapshot of the old one. You did this on
2026-12-10, from 2 GB to 4 GB. The steps, in order:

1. **Stop everything, the order mattering.** Open a maintenance window first
   (`sudo ti-maintenance start 30m`, the longest allowed: [alerts and
   dashboard](alerts-and-dashboard.md), "Maintenance windows"), so the units
   you stop do not page. Once the instance itself is stopped nothing pings
   the outside heartbeat, so expect Healthchecks to page you after about 20
   minutes, and expect other pages too if the move outlasts the window.
   First the adapters (`sudo systemctl stop ti-adapter-boost ti-adapter@trad-ira`).
   **If an adapter's stop fails, stop there and read its journal**
   (`journalctl -u ti-adapter-boost` or `journalctl -u ti-adapter@trad-ira`)
   before stopping any engine. Then the engines
   (`sudo systemctl stop ti-engine@boost ti-engine@trad-ira`), then the
   dashboard, both Gateways and every `ti-*` timer. **A clean engine stop
   ends its run**: the engine writes its journal's end, and its next start is
   a fresh run, not a resume. So after the move each account needs a fresh
   run with your approval (`operator approve`, a new `TI_RUN` and `TI_AS_OF`
   in `run.env`: [restart](restart.md)) and a new warm-up before its adapter
   starts. **Finish before the close**, 16:00 New York: 21:00 UTC in winter,
   20:00 UTC in summer, 13:00 New York on an early close ([paper
   trading](paper-trading.md), "A paper day"). By then each account's engine
   must be started, its warm-up delivered, and its adapter running with its
   first reconciliation recorded. An account that misses this has no reading
   of that close, and the next morning's session is withheld
   (`stale-account-snapshot`; [first paper order](../runbooks/first-paper-order.md),
   D15). Once the adapter that holds a late batch is installed ([IBKR
   adapter](ibkr-adapter.md), "A batch held for a later session's file"),
   a run started after a later session's close waits for that session's
   file and decides it; the held session is still not decided, and a start
   during market hours with a file undelivered still withholds it, so the
   rule still applies during market hours.
2. **In the Lightsail console:** stop the instance, take a snapshot of it,
   and create a new instance from the snapshot on the bigger plan, in the
   same Region.
3. **Check the new server's identity before you trust it.** A new instance
   made from a snapshot has new SSH host keys, so `ssh` warns that the host
   key changed. That is expected: over Tailscale the machine you reach is
   already proven by its Tailscale node key, which the snapshot carried
   over. Still, before trusting the new SSH key, read the fingerprint it
   offers over the Tailscale address (`ssh-keyscan` of that address, piped
   to `ssh-keygen -lf -`) and compare it with the one `ssh` shows. If
   available (the AWS CLI logged in on your Mac), `aws lightsail
   get-instance-access-details` gives the instance's host keys from AWS
   itself, a second source to compare with. Then remove every saved entry
   for the old key, under each name you reach the server by:
   `ssh-keygen -R trend-investing-1`, `ssh-keygen -R` with its Tailscale
   address, and `ssh-keygen -R` with its `.ts.net` name; then connect again.
   Lightsail's browser SSH does not work on this server, so do this from
   your own terminal.
4. **Delete the firewall rules Lightsail adds** to the new instance (HTTP on
   port 80 and SSH on port 22, in its Networking tab). The server is reached
   only over Tailscale, and the old instance had no Lightsail firewall rules
   either.
5. **Turn on automatic snapshots** for the new instance: they do not carry
   over from the old one.
6. **Unlock the secrets** from a real terminal, since it asks for your
   passphrase: `ssh -t ubuntu@trend-investing-1 sudo ti-unlock` ("Unlocking
   the secrets after a boot"). `ti-unlock` itself starts the joint Gateway
   (`ti-gateway`), which sends its phone prompt: approve it. The server keeps
   its Tailscale name, `trend-investing-1`.
7. **Start everything else:** the IRA's Gateway by hand
   (`sudo systemctl start ti-gateway@trad-ira`, and approve its prompt),
   then each engine as a fresh run you approved, its warm-up, its adapter
   (for the Traditional IRA, the same-day probe after it), the dashboard and
   the timers ("What you start by hand"). Check each account's
   reconciliation matched (`journal-query`, or the daily summary), and end
   the maintenance window if it is still open (`sudo ti-maintenance end`).
8. **Keep the old instance stopped for about a week** as the way back, then
   delete it and its snapshot. A stopped instance still costs money.
   **Never start the old instance while the new one exists**: it is a clone,
   with the same Tailscale identity and the same IBKR logins, so the two
   would fight over both. To go back, stop the new one first, and know that
   anything recorded since the move (journals, ledgers, recordings) exists
   only on the new one.

## Measuring the server

Boost lesson L1 requires a week of evidence with the Gateway, all three
engines and adapters, data jobs, reporters and dashboard sharing the
server before the IRAs go live. This measures the existing server; the owner
decides whether its figures require a larger instance (ADR 0026). The owner
moved it from 2 GB to 4 GB on 2026-12-10, after the out-of-memory kills
described under "Memory", so a week measured before that date describes the
old server. Run the
accounts in dry-run; the paper and restart gates remain separate.

`deploy/memory.py` uses only Python's standard library and `systemctl`.
`ti-memory.timer` samples every five minutes, including weekends, into
`/var/lib/trend-investing/memory/<week-start>.jsonl`. Provisioning installs
the script, units, directory and `MemoryAccounting=yes` service drop-ins;
it **does not enable the measurement timer** or choose a week. Existing
evidence is append-only. Keep each week's JSONL and report, failed weeks
included; never truncate or replace one to obtain a passing report.

For an existing server, install by hand from the staged repository root:

```bash
sudo install -m 0755 deploy/memory.py /usr/local/libexec/trend-investing/memory.py
sudo install -m 0644 deploy/systemd/ti-memory.service deploy/systemd/ti-memory.timer /etc/systemd/system/
sudo install -d -o ti-trader -g ti-trader -m 0750 /var/lib/trend-investing/memory
for file in deploy/systemd/*.service; do
  unit=$(basename "$file")
  sudo install -d -m 0755 "/etc/systemd/system/$unit.d"
  printf '[Service]\nMemoryAccounting=yes\n' | sudo tee "/etc/systemd/system/$unit.d/memory.conf" >/dev/null
done
sudo systemctl daemon-reload
```

Choose the first of seven **UTC dates** in `memory.env`. An arbitrary start
date is allowed. Start at its midnight for the fullest coverage; starting
later on that date records a partial first day explicitly. For example,
replace `YYYY-MM-DD` below with the chosen date. This file holds no secret:

```bash
printf 'TI_MEMORY_WEEK_START=YYYY-MM-DD\n' | sudo tee /etc/trend-investing/memory.env >/dev/null
sudo chmod 0644 /etc/trend-investing/memory.env
sudo systemctl enable --now ti-memory.timer
sudo systemctl start ti-memory.service
sudo systemctl status ti-memory.service --no-pager
sudo systemctl list-timers ti-memory.timer --no-pager
```

On that same day, after the selected UTC week has begun, check that the
JSONL has a new record and check the `active_state` of all three engines,
all three adapters and the Gateway. Missing/inactive services are recorded,
not assumed to be running. An active unit with unavailable counters fails
the sample and pages through `OnFailure`; check `MemoryAccounting` and, for
an already running unit, use `sudo systemctl set-property --runtime <unit>
MemoryAccounting=yes`, then retry. The sampler records all loaded `ti-*`
services plus an explicit list of the accounts' services and the Gateway,
so even an inactive or unloaded required unit appears.

The record includes each unit's `MemoryCurrent`, `MemoryPeak`, active/load
state, the server's `MemTotal` and `MemAvailable` from `/proc/meminfo`, and
the installed timer text including instance drop-ins. Schedule changes
during the week remain visible in the report's `schedules`: each entry records
`since` (UTC), the installed `schedule` text and the number of `samples`
taken under it. A change and a return to an earlier schedule are separate
entries in timestamp order. The Flex
starts are Boost 05:30/06:30/07:30, Traditional IRA 05:45/06:45/07:45 and
Roth IRA 06:00/07:00/08:00 New York. Roth data runs at
06:30/07:30/08:30, thirty minutes after its Flex starts, before the 09:00
proof cutoff. The stagger separates starts; a slow Flex request can outlive
its fifteen-minute window, and each adapter still requires the executions
proof (Boost lesson L3).

After the seven dates, substitute the same start date and save the report:

```bash
sudo systemctl disable --now ti-memory.timer
sudo -u ti-trader python3 /usr/local/libexec/trend-investing/memory.py report \
  --week-start YYYY-MM-DD --record /var/lib/trend-investing/memory/YYYY-MM-DD.jsonl
```

Copy stdout to a new report file and keep it beside the JSONL. The sampler
appends nothing outside the selected week even if the owner leaves its
timer enabled. The report exits non-zero with `memory: FAIL: missing samples
for <date>` if any UTC day has no sample; malformed/truncated records also
fail. It states counts per day (288 expected), first/last observations and
the largest gap: a day with one observation meets the missing-day check,
but is visibly incomplete and is not enough evidence for a capacity decision.

All figures are bytes. Typical use is the median of available
`MemoryCurrent` observations per unit. `peak_bytes` includes the largest
cgroup `MemoryPeak` seen: this is a lifetime high-water mark and can predate
the week, and a short-lived job can finish between samples without leaving
a readable counter. `sampled_peak_bytes` is the highest observed
`MemoryCurrent`; neither claims to capture every short spike. Unavailable
counters are null with observation counts and unit states, never invented
zeros. Each sample also keeps the raw CPU counters (`cpu`: total and steal
ticks since boot, null when unreadable). Server peak and median use `MemTotal - MemAvailable` at each sample;
they include the whole host, and are never a sum of non-simultaneous unit
peaks. Compare these figures and coverage with `capacity_bytes`, and retain
the schedule under which they were taken before making the owner's sizing
decision.

## CPU steal

**Built, not yet installed on the server.**

CPU steal is the share of time the server wanted the CPU and the machine
under it gave that time to someone else. A high reading usually means the
plan's burst CPU credits have run out. On 2026-11-25 it reached 58 to 77%;
the network service then gave up, and the server was offline for about a day.

`ti-cpu-steal.timer` runs `memory.py steal` every five minutes, in every
week, the measurement week above included; it does not depend on that week.
Each run writes one line,
such as `cpu-steal: 4.2% over 300 s`, to `journalctl -u ti-cpu-steal`.

- **When it pages.** Steal above 30% for 15 minutes (three readings). The
  unit fails, which is the page ("A failed unit"), and it goes on failing
  without a second page until steal has been at or below 30% for 15 minutes.
- **A reboot** resets the counters. That reading is logged as unknown. It
  counts as neither high nor low. Time counted before a reboot, or before an
  outage, is kept however long the gap: two high readings, a day offline and
  one high reading after the boot open a page.
- **A corrupt saved record** (the file the check keeps between runs) fails the
  unit, because a page may have been open and the record can no longer say.
  The page and the journal say `the saved readings were corrupt, so an episode
  is taken as open`. The check starts counting again
  by itself, and the page resolves once steal has been at or below 30% for 15
  minutes. There is nothing to repair.
- **Counters that cannot be read** fail the unit too, so you are told. They
  never count as low, and never end a page that is open.

The page follows the paging policy for operational incidents ([alerts and
dashboard](alerts-and-dashboard.md)): outside a session-near period it goes
to the alerts repository and ntfy, not to the phone.

## The network watchdog

**Built, not yet installed on the server.**

`ti-network-watchdog.timer` checks the primary network interface every
minute. It does nothing in the first three minutes after a boot. The primary
interface is the one that carries the default route. After a boot with
no route it is the only Ethernet interface that `systemd-networkd` manages.

- **Down** means `networkctl` calls the interface `failed`, or it has no IPv4
  address. Two down readings with no good reading between them restart
  `systemd-networkd`. A reading that can't be made (unknown, below) neither
  counts nor clears. A change of primary interface starts the count again
  from the next down reading; it keeps the waits below and any incident
  already open, with its page, which names the interface the incident
  started on. The watchdog never reboots the machine and touches no
  Gateway, engine or adapter.
- **If that does not help** it tries again after 5, 10, 20 and 40 minutes,
  then once an hour. The waits start over only after an unbroken hour with the
  network up, so an interface that comes and goes is not restarted in a loop.
  A reading that is down, unknown or without a default route starts that hour
  again.
- **Unknown** means a command did not answer, or more than one interface
  could be the primary one. It is logged, and nothing is done. While a
  page is being repeated (below), it keeps the page open and uses up no
  repeat. From the 30th unknown reading in a row (about half an hour) the
  unit fails, which pages you once, with the line "no reading has worked for
  30 runs in a row, so the network is not being watched". It stays failed
  until a reading works.
- **A restart command that fails or does not confirm in time** (`systemctl`
  refused, or did not answer within a minute) is logged as "the restart
  command failed or did not confirm in time ...; the restart may or may not
  have happened": after a timeout, the restart systemd queued may still run.
  It counts as an attempt, so it sets the waits and pages like any other,
  but not as a confirmed restart: the page then reads "... was restarted 0
  time(s) (1 of 1 restart command(s) failed or did not confirm in time) and
  the network is back".
- **The page** comes once the network is back: the unit fails with the line
  "... was restarted 1 time(s) and the network is back". It fails for three
  runs, so that a page lost while the network settles is sent again; each
  channel still gets one. The next good run ends the incident. If a restart
  attempt does not clear the failure but the interface still has the
  default route, you are paged then: "... is still failed after 1 restart
  attempt(s) of systemd-networkd, 1 of them confirmed, though ... still has the
  default route". A default route is what the watchdog sees, not proof that
  traffic flows. The unit goes on failing until the interface recovers, so
  the recovery is part of the same incident and is not paged again: the
  incident ending is the news, and the journal has the "network is back" line.
- **While the server is offline nothing can be sent from it.** The outside
  heartbeat tells you ([The outside heartbeat](#the-outside-heartbeat)).

`journalctl -u ti-network-watchdog` has every reading and restart.

**Installing both.** Install a release of the programs that knows the two
units first ("Upgrading the programs"), then run `sudo deploy/provision.sh
services`. An older reporter refuses the new names in its unit file and would
fail at every firing, so `services` installs nothing beside one and says
"does not know". For the same reason `sudo ti-release --rollback` refuses a
previous build whose reporter does not know the names, and `sudo ti-release
vX.Y.Z` refuses such a tag: roll forward instead.

Then check that the watchdog can read the network. Once the server has been up for
three minutes, run `sudo systemctl start ti-network-watchdog.service` and
`journalctl -u ti-network-watchdog -n 5`. The last reading must say "... is
up", not "unknown reading".

To turn either off: `sudo systemctl disable --now
ti-network-watchdog.timer` (or `ti-cpu-steal.timer`); the next
`provision.sh services` enables it again. The Mac mini's container installs
both units and enables neither.

## The clock

The program compares the server's clock with IBKR's. If the server's clock
runs behind IBKR's, the account reading looks as if it comes from the future,
the engine treats it as stale (ADR 0019 allows no tolerance for that), and it
blocks every sell until the clock is right. A drifting clock therefore shows
up first as a withheld sale, so the server is set up to keep its clock right
from the start.

`sudo deploy/provision.sh clock` (also part of `all`) makes sure a time
service is running and then runs the check, and it refuses to finish if the
check fails. A time service the server already has (chrony, ntp, ntpsec, openntpd or
`systemd-timesyncd`) is kept, turned on for the next boot and, if it was
installed but stopped, started; if it will not start the step refuses and names
it, so you can start or remove it yourself. The one exception is
`systemd-timesyncd` inside a container: there a failure to start is logged and
the outside check below decides, while any other daemon that will not start
still refuses (on a server of its own, `systemd-timesyncd` refuses too). Only when none is installed is
`systemd-timesyncd` installed and turned on. On a server of its own the clock must be reported
synchronised by `timedatectl`. Inside the Mac mini's container the Mac keeps
time and the container usually shows no time service of its own, so there the
check compares the clock with the time an outside website reports, and fails
if they differ by more than 2 seconds. It reads the local clock before and
after the request and compares the website's time with the midpoint, so a slow
connection does not count against the clock; a request that takes longer than
2 seconds (`TI_CLOCK_MAX_ROUNDTRIP_SECONDS`) is thrown away and the next
website tried. Only HTTPS websites are used. If a website's cache says its
time is old (an `Age` header, common behind a CDN), that many seconds are added
back, but only when `Age` is a whole number up to an hour; any other `Age`
makes that website unusable. A fresh answer has no `Age`, or an `Age` of 0, and
nothing is added. The limit can be changed with
`TI_CLOCK_TOLERANCE_SECONDS`. On a slow home link every website may take more
than 2 seconds; `sudo` drops environment variables, so raise the limit in the
file `/etc/trend-investing/clock.conf`, which the check reads (the clock step
creates the folder `/etc/trend-investing`, owned by root, if it is missing, so
this works on a fresh server; the file should be owned by root and readable by
all, which `tee` gives you):
`echo TI_CLOCK_MAX_ROUNDTRIP_SECONDS=5 | sudo tee -a /etc/trend-investing/clock.conf`.
`tee -a` appends, so lines already in the file are kept; if a key is written
twice, the last line for it wins.
The tolerance can be set there too, as `TI_CLOCK_TOLERANCE_SECONDS`, but only
to a whole number of seconds from 1 to 60; anything else is refused. A value set in the
environment of a run by hand overrides the file, and a value that is not a
positive number is refused. If the container cannot
reach any reference, that also fails, because a clock that could not be
checked is not a checked clock. On the Mac mini, a failure means the Mac's own
"Set time and date automatically" is off or wrong.

When the server reports "synchronised" inside a container, that is the
report of the kernel the container runs on. On a Mac that is the Linux virtual
machine that Docker runs, not macOS itself, so the report says nothing
about the Mac's own clock; it is accepted because the container shares that
virtual machine's clock. To check that claim against an outside website too, run the
check with `TI_CLOCK_VERIFY=1` in front of it.

The `clock` step installs the check before it runs it, so you can run it
yourself at any time after that step (even if the step failed), and after any sale is withheld with the
reason `stale-broker-snapshot`:

```
/usr/local/libexec/trend-investing/clock-check.sh
```

It prints `clock: ok ...` or says what is wrong and exits with an error. The
reporter runs this same check at every firing (every 5 minutes) and pages you
once for the whole server when two checks in a row fail, with the skew it
measured and the remedy, and resolves the page when a check passes; the daily summary
ends with the last check's time and result ([alerts and
dashboard](alerts-and-dashboard.md), "Alerts this chapter explains"). Running it
by hand is how you confirm the fix.

## The Traditional IRA's Gateway

`ti-gateway@trad-ira.service` runs alongside Boost's unchanged
`ti-gateway.service`, under the same `ti-gateway` user. It connects the
Traditional IRA adapter to localhost port **4003**, using only
`/run/trend-investing/secrets/ibkr-login-trad-ira.env`. The joint login selector
(`ti-gateway-login`) does not affect this instance. The shared service user is
not a security boundary between Gateways; separate service directories and
fixed displays prevent accidental state/display collisions.

Run `sudo deploy/provision.sh services` after installing the pinned Gateway
application (`provision.sh gateway`). This creates `gateway-trad-ira.env` under
`/etc/trend-investing/`, creates the instance directories and installs the
template without enabling it. The IRA's Gateway shares the joint's installed
application, with its own settings, logs and state. For a Gateway upgrade to a
new build, stop **both** Gateways before running `sudo deploy/provision.sh gateway`.
Keep both stopped while running `sudo deploy/provision.sh services`, which
writes `GATEWAY_MAJOR` into both `gateway.env` and `gateway-trad-ira.env`.
Then start each Gateway; both start on the new build.
Runtime/config/staged login, settings/counter/reset wait and logs live under
`/run/ti-gateway-trad-ira`, `/var/lib/ti-gateway-trad-ira` and
`/var/log/ti-gateway-trad-ira`, respectively. The joint's settings and state
remain separate.
The joint command stays `xvfb-run -a`. Instances require `TI_GATEWAY_DISPLAY`,
an integer from 1 to 999: Traditional IRA uses **100** (`xvfb-run -n 100`);
reserve **101** for Roth if provisioned. `PrivateTmp` hides display lock files
between services, so instances must use distinct fixed numbers.
Instances also require a valid `TI_GATEWAY_API_PORT`. It must be one of the
guarded ports **4001–4004** ("The server's own guard on the Gateway's ports",
below), and an instance must not use the joint Gateway's own ports, 4001 (live)
or 4002 (paper): the Traditional IRA uses 4003 and the Roth reserves 4004. The
joint Gateway, when it overrides its port at all, must use 4001 or 4002, never
an instance's 4003 or 4004. Any
other value stops that Gateway before it starts. For the Traditional IRA's
Gateway, `journalctl -u ti-gateway@trad-ira` shows `render-ibc-config: API
port … is outside the guarded ports 4001-4004` or `… is the joint Gateway's
(4001 live, 4002 paper)`; set the port back to 4003 by rerunning
`sudo deploy/provision.sh services`, which rewrites
`/etc/trend-investing/gateway-trad-ira.env`. For the joint Gateway,
`journalctl -u ti-gateway` shows `… is outside the guarded ports 4001-4004` or
`… belongs to a Gateway instance`; remove `TI_GATEWAY_API_PORT` from
`/etc/trend-investing/gateway.env` (rerunning `sudo deploy/provision.sh
services` rewrites that file without it).

Provisioning refuses symlinked instance directories, including `Jts`, and
creates the instance's `Jts` settings directory owned by `ti-gateway`.
Under `ProtectSystem=strict`, the instance may write within the joint's
installation only in `/var/lib/ti-gateway/Jts/ibgateway`: Gateway's own
install4j restarter writes `1050/.install4j/restarter.log` there (observed on
the server at 23:45 ET on 2026-11-03). The instance's own directories are also
writable; the joint's settings, logs and state remain separate. Restart times
are staggered so the two Gateways do not restart together.
If the existing joint selector
names anything other than `joint` or `live`, `provision.sh services` refuses
before installing files. Run `sudo ti-gateway-login joint` to select the joint
login, or select `live` if intended; provisioning never rewrites that choice.

Traditional IRA restarts at **11:55 PM** nightly and **09:20** on Sunday,
New York time; the joint keeps 11:45 PM and 09:00. The nightly time stays
inside the joint's IBKR reset window, **23:40–01:00 ET**, so the bounded
reset-wait policy applies while the two Java processes restart separately.

After unlocking the secrets, use:

```sh
sudo systemctl start ti-gateway@trad-ira.service
sudo systemctl status ti-gateway@trad-ira.service
sudo journalctl -u ti-gateway@trad-ira.service --since today
sudo ss -ltn 'sport = :4003'
sudo systemctl stop ti-gateway@trad-ira.service
```

Confirm `Login has completed` before starting `ti-adapter@trad-ira.service`.
Existing adapter JSON files are preserved by provisioning: if already present,
set `port` to `4003` in `/etc/trend-investing/adapters/trad-ira.json` before
starting that adapter. Its `ExecStartPre` refuses a JSON port that differs
from `TI_GATEWAY_API_PORT` in `/etc/trend-investing/gateway-trad-ira.env`,
naming the configuration file and expected port. It also refuses, naming
the Gateway file, a `TI_GATEWAY_API_PORT` outside the guarded 4001–4004 or
equal to the joint Gateway's 4001 or 4002, even when the JSON port matches it. New examples already use this port. The Roth example
reserves **4004**; its Gateway is not provisioned or enabled in this slice.
On the Mac mini both Linux Gateway units are masked. The adapter template
unit override removes the instance Gateway dependency and requires port **4002**
against the external Mac Gateway; existing JSON files must be set accordingly.
Run `sudo deploy/provision.sh firewall` to deny inbound 4003/4004 as well as
4001/4002. The same IBC local-client restriction applies to both Gateways.
Each reporter checks its own Gateway: Boost watches the joint Gateway, and
`ti-reporter@trad-ira` watches the Traditional IRA's Gateway and only its adapter.
The IRA's pages say “IB Gateway (trad-ira) is logged out” or “IB Gateway
(trad-ira) is logged in but IBKR's servers are unreachable”. A failed IRA
Gateway also pages through its failure hook, with the next reporter firing as
backup. The shared failure record prevents duplicate pages from those paths.
On the Mac mini there is no `gateway-trad-ira.env`, so `ti-reporter@trad-ira` skips the
Gateway check and Boost's check reads only Boost's adapter: a lost IBKR link seen
only by the IRA's adapter there is not paged. Paper trading runs on the server; on
the Mac mini, watch the IRA adapter's journal by hand if it is ever run.

The IRA's restart windows come from `/etc/trend-investing/gateway-trad-ira.env`;
its outage and delivery record is `host-gateway-trad-ira.json` in the reports
folder. Boost keeps `host-gateway.json`, its existing titles and restart times.
A reporter whose Gateway environment file is absent (Roth today) quietly skips
this check. An existing but unreadable or invalid file fails that firing, so a
configuration fault cannot silently disable monitoring. Flex credentials remain unchanged.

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

For an IRA page, use `sudo systemctl restart ti-gateway@trad-ira` when the
remedy calls for a restart, and read its healer with
`journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. The healer's template
argument is the full adapter unit name. Use the gates below before restarting;
the reporter only observes and pages, and never restarts anything.

## Stopping a Gateway on purpose

`sudo systemctl stop ti-gateway` (or `ti-gateway@trad-ira`), a `restart`,
or a server shutdown does not fail the Gateway unit or send its "failed"
page. The reporter's own checks are unchanged: a Gateway that stays down,
or an adapter that fails meanwhile, still pages as its own sections say. The
Gateway's start program answers
systemd's stop signal by ending IBC and exiting with status 143 (128 plus
the signal's number, 15), and both Gateway units count that status as a
clean stop (`SuccessExitStatus=143`). The other failing exits, such as a
refused login or the bound on login attempts, still fail the unit and page
as described under "A failed unit".

IBKR allows one session per username. A running Gateway now ends any other
sign-in with its username and pages the owner, as described in
[When another login takes the Gateway's session](#when-another-login-takes-the-gateways-session)
(the app and website behavior is expected but not yet confirmed by a real event).
Stop the Gateway before signing in with its username. The two Gateways are
switched off differently:

- **The IRA's Gateway.** Before you sign in with the IRA's username, note
  its state with `systemctl is-enabled ti-gateway@trad-ira` and
  `systemctl is-active ti-gateway@trad-ira`, then run
  `sudo systemctl disable --now ti-gateway@trad-ira`: the reporter's Gateway
  check then skips it (see "The Traditional IRA's Gateway"); an IRA adapter
  that fails meanwhile still pages. Enabling it does not bring it back after
  a reboot: at boot the secrets are locked, so systemd refuses it, and
  `ti-unlock` starts only the joint one. Enabling does decide whether you are
  told it is down: the reporter's Gateway check skips it while it is stopped
  and not enabled. Provisioning does not enable it. After you sign out, put it
  back as you noted it: if it was enabled, `sudo
  systemctl enable --now ti-gateway@trad-ira`; if it was only running,
  `sudo systemctl start ti-gateway@trad-ira`; if it was off, leave it.
- **The joint Gateway.** Only stop it, `sudo systemctl stop ti-gateway`, and
  never disable it: the reporter always checks it, and after a reboot the
  secrets unlock starts it only if it is enabled. While it is stopped
  the reporter can page it as down, so open a maintenance window first
  (`sudo ti-maintenance start`, 15 minutes unless you name a length up to
  `30m`) for a short sign-in. After you
  sign out, `sudo systemctl start ti-gateway` brings it back.

## When another login takes the Gateway's session

A phone login using the Gateway's IBKR username previously left the Gateway
waiting at the “Existing session detected” dialog: IBC's `manual` setting
left that choice to a person.

Every Gateway now uses `ExistingSessionDetectedAction=primary`. IBC 3.24.2's
`config.ini` documents this against another TWS or Gateway session: the
existing session continues and the new one ends; if another session ends the
existing session, it reconnects automatically. The same is expected for the
IBKR app and website, but is not yet confirmed by a real event. The setting is
used by Boost's `ti-gateway` and each `ti-gateway@<instance>`.

The urgent page “IB Gateway session used by another login” (with the instance
name for a separate Gateway) means another login, such as the IBKR app or
website, used that Gateway's username. Stop using its username anywhere else.
If the Gateway's logged-out page follows, the setting did not hold, and that
page's remedy applies. This notice does not say the Gateway is down and does
not keep a logged-out incident open. Its class is **capital-safety**: this
urgent one-shot goes to every channel at once, at any hour, and resolves
itself immediately after delivery. It cannot wait for session-near because it
resolves at once. Channels that take delivery are resolved even while another
channel is set aside; the notice stays pending until that channel returns and
takes delivery. A failed save of the reporter's state no longer holds a notice
back: it goes with a title starting "Reporter state not saved." and may repeat
at the next firing.

To look at the account, use the dashboard, or use a separate IBKR username
for the app with access to the account. Keep the Gateway's username for the
Gateway alone. Decide this choice again before live trading: live uses one
login for every account, so a competing login can affect all of them.

Each Gateway's owning reporter reads its journal every five minutes and pages
each new “Existing session detected; event=Opened” line once. It keeps the
newest seen timestamp and pending delivery receipts in its existing Gateway
state. At the first real journal read without that timestamp, it records older
lines as seen and pages only lines from the last 15 minutes, so installing it
never pages an old event. A skipped firing for an inactive, disabled instance
drains pending notices only; it does not read the journal or initialize that
timestamp. An unreadable journal fails the
check; it never means there was no event. The notice does not change login,
logout or account evidence (ADR 0019).

## The Gateway is logged out

**Gateway healer.** When an adapter exits 3 and its own invocation journal
contains the exact “a Gateway restart is the remedy” diagnostic, the root
oneshot `ti-gateway-heal@.service` applies these gates. Every decision and step
has the stable journal prefix `gateway-heal:` and a `row=` label. In the
`step=` label, `restart-intended` and `adapter-start-intended` mean only that
the healer means to act: a final check can still refuse, shown as
`restart-vetoed` or `adapter-start-vetoed`. Only `restarted` (the new Gateway
invocation is confirmed) and `adapter-started` (systemd reported the start
done) say it happened. An intended step with neither after it was not
confirmed; read the lines that follow. The
program comes with each release (`sudo ti-release <tag>`, "What a release
carries" above); `deploy/provision.sh services` installs its unit and hooks,
and installs the program itself only where no release is installed yet or the
installed release was saved by the six-program `ti-release` and does not carry
it. Installation needs the owner's yes. It is not enabled as a boot job. The Mac mini's masked Gateway
cannot qualify; its Gateway remains the owner's macOS app.

Recovery routes are fixed: `ti-adapter-boost.service` uses `ti-gateway.service`,
`/var/lib/ti-gateway-heal/` and `/var/lib/ti-gateway/login-failures`, exactly as
before. `ti-adapter@trad-ira.service` uses `ti-gateway@trad-ira.service`,
`/var/lib/ti-gateway-heal/trad-ira/` and
`/var/lib/ti-gateway-trad-ira/login-failures`. The Roth follows the same naming
if provisioned later. Each healer reads its Gateway's environment file
(`gateway.env` for Boost, `gateway-<instance>.env` for an IRA). Unknown adapters
are refused. Reservations (`last-restart.json`) stay within the selected
healer directory (`/var/lib/ti-gateway-heal` for Boost,
`/var/lib/ti-gateway-heal/<instance>/` for an IRA); neither account's trigger
reads or writes the other's reservation or restarts the other Gateway. One
lock, `/var/lib/ti-gateway-heal/lock`, is shared by every healer, so only one
recovery runs on the server at a time.

Before a restart and again before starting the adapter, the healer checks the
current Gateway invocation's journal. Only a line that is exactly
`IBC: Login has completed` counts as a completed login. IBC's own complete
date and time stamp in front of it (`2026-11-20 13:05:45:805 `), and
whitespace around it, are allowed; any other text before or after it,
including a partial stamp or one that is not a real date and time, is
not. A quoted or negated mention (for example a
diagnostic that ends with the line) and a second-factor prompt do not
count. A later logout, login refusal, new IBC launch or failed launch
invalidates the earlier completion.

| Case | Healer action / journal row |
|---|---|
| Exit 3 with the remedy, outside windows, logged in, no recent restart | `eligible`: reserve the restart, restart the adapter's own Gateway once, wait at most ten minutes for a completed login in the new invocation, then start only its own adapter by unit name. This is the same unattended login as the scheduled restarts |
| A Gateway invocation newer than this adapter’s loss has completed login | `already-restarted`: re-check the gates and start only its own adapter, without another restart |
| Restart needed, but one occurred in the last two hours | `rate-limit`: nothing; the existing operational page stands |
| Inside the adapter schedule, 23:40–01:00 ET, or the Sunday cold restart with a 10-minute margin either side | `window`: wait for the union to end, then re-check once; a changed schedule can still refuse recovery |
| Login counter nonempty before restart, or refused-login/retries-stopped/reset-wait evidence | `login-problem`: nothing; leave login recovery to the existing handling |
| Gateway shows LOGGED_OUT, is inactive, or lacks current login evidence | `logged-out`: nothing |
| Owner resets the adapter's failed state, or its invocation changes | `owner-stopped`: nothing; recovery requires the same invocation still in `failed` state at every re-check |
| Another healer, for either Gateway, holds the shared lock | `another-healer`: wait for the lock within the same ten-minute recovery deadline. Logged once when the wait starts (`step=wait`) and once when it ends: `step=acquired waited=<time>`, or `login-timeout`, `step=waiting-for-healer waited=<time>`, the wait in whole seconds |
| Evidence cannot be read or validated, including the restart ledger | `evidence-error`: stop without another action; fix the named evidence fault |
| Exact remedy absent, or incident-loss evidence missing or unusable | `no-remedy`: nothing; the invocation cannot establish this recovery incident |
| Any other adapter exit | `other-exit`: nothing |
| Restarted but no login within ten minutes | `login-timeout`: stop; the existing failed-unit hook and reporter still page |
| Same failed invocation, or a failure predating the last restart, without a newer logged-in Gateway invocation | `same-incident`: nothing, even after two hours |
| A restart is needed, but a relay is active or a hand-over is unresolved | `order-busy`: nothing; read and settle the adapter's evidence through the existing procedure. The row ends with the account whose relay is running or whose hand-over is unresolved, and why |
| The busy-order check itself cannot be made (a missing adapter folder, a permission or file fault) | `guard-unreadable`: nothing; the journal line names the fault, which is a server problem to fix, not an order. Recover as "After `guard-unreadable`", below, says |

**After `guard-unreadable`.** If an IBKR-unreachable notice is open for this
Gateway, stop and tell the developer. Do not perform the steps below.
The healer does not try again, so the Gateway and the adapter wait for you.
The hand-over record of an adapter is
`/var/lib/trend-investing/adapters/<account>/pending.json.handover`. If the
folder or its `pending.json.handover` file was lost, or you cannot tell, stop
here: leave the adapter stopped, do not restart the Gateway, check IBKR's order
history and tell the developer. Without its mark, an order that reached IBKR and
was then cancelled or rejected could be sent again, and `relay.py resolve`
refuses an order that has no record. After a permission fault alone, with
nothing deleted, no such file means no hand-over. A missing `pending.json.lock`
means something was deleted: a record still there is good, and a missing one
counts as lost.

Only when the record survived (or there was none, as above):

1. Fix the named fault.
2. With every adapter that uses this Gateway stopped, read each one's record and
   settle every order it still marks `handing-over`, as for `order-busy`:
   [ibkr adapter](ibkr-adapter.md), "Every stop, and the command that settles
   it". If one cannot be read or settled, do not restart.
3. Then, only when none is left unsettled and outside a scheduled window, restart
   that Gateway (`sudo systemctl restart ti-gateway`, or
   `ti-gateway@<instance>`) and wait for "Login has completed" in its journal.
4. Start its adapter (`sudo systemctl start ti-adapter-boost`, or
   `ti-adapter@<instance>`).

The invariant is no login attempt that gateway-start would refuse, no action
inside a scheduled window, the nightly reset hour, or the Sunday cold restart
margin, once per incident, and
no restart between order hand-over and its journal record. The healer never
clears its Gateway's `login-failures` file. It conservatively refuses **any
nonempty counter file**, including retained reset allowances and old attempt
lines before the restart. Reset history never leaves the file by itself: an
accepted login or a restart keeps it after every allowance has expired, and only
a later reset refusal (which drops expired ones) or deleting the file by hand
removes it. So one nightly reset refusal can keep the healer standing down
(`login-problem`) for days after the Gateway is logged in again. The Gateway's
journal tells this apart from an active login failure: after each accepted login
it says "gateway-start: reset history kept after the accepted login: consumed
reset allowances M of 4 in 24h, K expired; the Gateway healer stands down
(login-problem) while … holds it". `gateway-start` writes a provisional attempt before
launch, then durably clears the attempts before publishing “Login has completed”
to the journal; it preserves reset allowances. After the restart, the healer
waits for the completed login and settled counter within the ten-minute bound;
refused-login evidence still stops it. It never erases gateway-start's accounting. Missing or
malformed schedule, counter read errors, and unreadable journals fail closed.
The schedule is `/etc/trend-investing/ibkr-maintenance.json`, as used by the
installed adapters, plus the mandatory nightly hour even if removed from that
file. The Sunday cold restart comes from `TI_GATEWAY_COLD_RESTART` in
`/etc/trend-investing/gateway.env` for the joint, or
`/etc/trend-investing/gateway-<i>.env` for an instance, with a 10-minute margin either side;
unreadable or malformed settings refuse recovery. Owner edits to the adapter
schedule cannot remove either Gateway window. Repeated DST boundaries use the
shared schedule parser's later end.

Every recovery takes every adapter's `pending.json.lock` and checks each
`pending.json.handover` under its lock, whichever Gateway
it restarts. Any active relay or unsettled hand-over blocks recovery.
The locks remain held through login and are released before starting the adapter. Provisioning creates these locks
exclusively as the adapter user, mode 0600,
without following links or replacing existing files. A non-following descriptor
check refuses nonregular files, wrong ownership or modes; no root chown/chmod
is performed on these paths. The healer opens them read-only; the
adapter directories are read-only in its sandbox and its only capability is
`CAP_DAC_READ_SEARCH`. A missing lock refuses recovery. An abandoned `handing-over`
mark also refuses recovery; the healer never edits order records or restarts an
engine. Units and their fixed pending paths must remain as provisioned.

The joint reservation is `/var/lib/ti-gateway-heal/last-restart.json`; an
instance uses `/var/lib/ti-gateway-heal/<i>/last-restart.json`. Both are
root-owned mode 0600 in root-owned 0700 directories under root-owned `/var/lib`. The one shared lock serializes every healer, whichever Gateway it restarts;
the file and its directory are synced before the restart. After systemctl returns,
on success or failure, the healer saves the later of the reservation and completion
times as `LastRestart`; the two-hour limit counts from that time. A command failure or
a crash consumes the allowance rather than risking a duplicate. If the
final gate recheck refuses before the restart command is issued, the healer
restores the previous reservation, so a peer healer does not stand down as
`same-incident` for a restart that never happened. Never delete
this state to force a retry. Each healer starts only its own adapter.
Contending healers wait for the
shared lock within the same ten-minute deadline used for recovery, after any
maintenance-window wait. Once serialized, a Gateway invocation newer than this
adapter's loss, active and logged in, permits an `already-restarted` adapter start
without consuming or bypassing the two-hour limit on restarts. Every start
rechecks the shared gates and the same failed adapter invocation.
Only `systemctl --job-mode=fail restart <own Gateway unit>` and
`systemctl --job-mode=fail start <adapter unit>` are mutation commands; no PID or
process group is signalled. Reads retain their deadlines. Submitted mutations
have no client timeout: the healer holds its Gateway lock, and every relay lock
for a restart, until systemctl returns. Systemd rejects conflicting jobs and
bounds target starts by its default start timeout (90 seconds) and stops by
each unit's 60 seconds. A submitted job may
finish after the recovery deadline; subsequent evidence reads and actions then
stop. Relay locks are released before starting the adapter so its relay can run.

To veto a waiting healer for one account, run `sudo systemctl reset-failed <adapter>`
(for example `sudo systemctl reset-failed ti-adapter@trad-ira.service`). This
makes the adapter inactive, so the healer stands down with `owner-stopped`.
Stopping an already failed adapter does not clear its failed state and is not
this veto. The healer requires the same failed invocation at every re-check,
including after a weekend window wait and immediately before starting the adapter.
`reset-failed` is the only supported account-specific veto. It cannot reach a
healer that has already passed its last adapter check: that healer can still
start the adapter after the veto, so an inactive adapter straight after
`reset-failed` does not prove it stays stopped. After a veto, follow the
hand check below before you leave.

### Checking the adapter and its healer by hand

Use this read-only check after a veto or any `STOP` in B4 of the first
paper order runbook. Replace `<adapter>` with the full unit name, such as
`ti-adapter@trad-ira.service`. Replace `<healer>` with
`ti-gateway-heal@<adapter>.service`, keeping the adapter's own suffix.
For Boost, use `ti-adapter-boost.service` and
`ti-gateway-heal@ti-adapter-boost.service.service`. A short name can miss
a pending job.

Run each command once, in order. Check its output and exit code
(`echo $?` immediately afterwards) before going on. Stop at the first
failed check.

1. `SYSTEMD_COLORS=0 systemctl show -p LoadState --value <healer>` exits 0 and prints exactly `loaded`.
2. `SYSTEMD_COLORS=0 systemctl show -p ActiveState --value <healer>` exits 0 and prints exactly `inactive`.
3. `SYSTEMD_COLORS=0 systemctl list-jobs --no-pager <adapter> <healer>` exits 0 and prints exactly `No jobs running.` or `No jobs listed.`.
4. `SYSTEMD_COLORS=0 systemctl show -p LoadState --value <adapter>` exits 0 and prints exactly `loaded`.
5. `SYSTEMD_COLORS=0 systemctl show -p ActiveState --value <adapter>` exits 0 and prints exactly `inactive`.

If any command exits non-zero or prints anything else, change nothing:
do not run stop, reset-failed or start on either unit. Keep every file and ask a person.
Only when all five pass, in this order, may you leave.

This is the end of the hand check.

**What the checks cannot close.** Before each mutation, the healer reads the
Gateway's status and confirms the unchanged invocation, reads the counter and
schedule and checks the counter, reads that invocation's journal for login
problems and logged-in evidence, then reads the counter and schedule again and
checks the counter again. It reads the adapter's status last to honour the
owner's `reset-failed` veto, then evaluates the rate limit, deadline and window
using the last schedule read before acting. The owner's veto has no other
backstop, so it takes priority over another login or counter read. Evidence can
still change during the final adapter-status query or between that query and
the mutation. A missed logout or counter change is accepted because
`gateway-start`, the Gateway's own start program, counts and caps login attempts
whatever the healer does; an adapter started against a logged-out Gateway only
fails. The healer restarts only a Gateway its own journal showed logged in
during the same check. These sequential checks cannot form an atomic snapshot.

A second failure of the same adapter during a healer's wait is not recovered
automatically. Starting the already-waiting healer does not queue another run;
the waiting run rejects the changed adapter invocation. That second failure
still pages as an operational alert and requires owner recovery.

The paper login has run unattended at every nightly and Sunday restart so far.
A healer restart uses that same unattended login. If IBKR ever requires a phone
approval, approve it when prompted; without approval the login times out and
the existing page stands. The healer does not promise unattended recovery from
a new authentication requirement.

IB Gateway can sit logged out of IBKR while its unit still shows `active`:
the nightly restart at 11:45 PM logs in again, IBKR sometimes answers a login
that worked minutes before with "Unrecognized Username or Password", and IBC
leaves that dialog open for hours. Nothing reaches IBKR meanwhile, and no unit
has failed to tell you. Two things now cover it.

**The reporter reads the login evidence.** Every five minutes the owning
reporter reads IBC's journal and the adapter journals. IBC's newest login event
being a refusal, login dialog or stopped retries counts as logged out. Adapter
1100/2110 counts only after at least three continuous hours of unrestored loss
in the adapter's current invocation. A newer `ibkr adapter starting` ends loss
evidence from earlier invocations, even if the new invocation exits before
connecting; within an invocation, only restoration (`state=connected reason=restored`,
1101/1102) or successful reconciliation (`ibkr reconciled client_id=`)
ends loss in the adapter's own journal.
Plain `ibkr link connected` and `state=connected` API handshakes to the local
Gateway do not end loss evidence: during an IBKR outage the adapter reconnects
every five minutes and the Gateway reports 1100/2110 again, so repeated losses
retain the first loss time across those connects.

A completed login also ends a loss that is strictly older than it: the login
proves that the Gateway has reached IBKR since. This is what clears the page
after an adapter stopped during an outage, because a stopped adapter never
writes that the link came back. The rule is narrow, so that doubt keeps the alert:

- Only that Gateway's own login counts, and only while it is IBC's newest login
  event. One account's login never clears another Gateway's loss.
- A loss at the same time as the login, or after it, still counts. If the same
  adapter run also reported the loss before the login, with no restoration
  between, the three hours count from the first loss: a login that does not
  hold never restarts the clock.
- With no login event, or one dated more than two minutes ahead of the clock,
  the old loss still counts. A login line whose time cannot be read fails the
  firing, which pages as a failed reporter and resolves nothing.

After that login the stopped adapter is still yours to restart. An adapter that
exited with an error has its own page, `<host>: ti-adapter-boost.service failed`
(or the account's own unit), which a Gateway login does not resolve. One stopped
by hand has no page. If the clock was stepped back after the login was written,
a real loss can look older than the login until the clock passes the login's
time and the adapter reports the loss again (a running adapter does so about
every five minutes).

An incident the journals opened closes only on a completed login (while it is
IBC's newest login event), restoration or reconciliation at or after its own
start, with no line dated ahead of the clock. One first seen after the login that
outdates its loss therefore keeps reminding until the next completed login, or
until the restarted adapter reports restoration or reconciliation.

A silent IBKR session drop without an IBC event therefore takes
about three hours plus the ten-minute detection grace to detect; paging eligibility
can defer Pushover further. Any new adapter process starts that clock again (a restart by hand, an
install or the Gateway healer's start), which postpones this page; an adapter
that exits with an error is paged on its own as a failed unit. Within one
running process, plain reconnects never restart the clock; only restoration,
reconciliation or a newer completed login ends the loss. This detection limit still needs the owner's explicit
agreement before live money. Missing IBC journal access fails the firing. An
adapter journal read or parse failure also fails the firing. If IBC has already
established the outage, the reporter first decides and, when due, delivers that
outage with the adapter fault in its text, then returns the fault as the firing's
error. The firing still fails during grace or maintenance when no outage page
is due; its failure page remains open and the outside heartbeat is withheld.

A readable journal with no evidence opens no incident; an already open outage
requires a completed login, restoration or reconciliation at least as new as
its first observation to resolve. Adapter stops and restarts are not recovery
evidence. The one exception is an IRA's own Gateway that you have switched off
(stopped and not enabled): its incident resolves, which does not mean IBKR was
reached ([The Traditional IRA's Gateway](#the-traditional-iras-gateway)).

The resulting Gateway incident is **operational**, following the
[paging invariant](alerts-and-dashboard.md#paging-invariant): ntfy and an alerts
issue first; with `TI_ESCALATE_AFTER` at its default `session`, Pushover only when
a session is near (weekdays 05:30–16:00 ET on an NYSE session day), once detection
grace has passed. An incident still open when the next session-near period starts
pages then. A duration such as `30m` retains delayed escalation outside
session-near; `0` keeps immediate delivery after grace. Outside session-near,
the shared IBKR schedule holds Pushover through its window; a duration setting
counts its delay from the window's end, while `session` waits for session-near.
When qualifying 1100/2110 lines establish the outage and IBC's newest login
event is a completed login with no later logout, its title is
**“IB Gateway is logged in but IBKR's servers are unreachable”**. This is wording
on the same host Gateway incident and key, with the same detection grace,
routing, reminders and resolution.

While the incident stays open, the reporter remembers the IBKR-unreachable
notice and repeats the same instruction in the full message and on the phone
even after an adapter start or journal rotation — do not restart the Gateway
or start the affected adapters yourself.
With IBC's newest login event a completed login, any adapter loss that no
restoration, reconciliation or newer completed login has ended selects this
notice, however young and across adapter starts; once selected, the host's
Gateway state keeps it (`ibkr_unreachable`) until the incident closes. Only
evidence from IBC that the Gateway is logged out (a logout, a refused login,
stopped retries, or a Gateway start whose login has not completed, the
healer's own restart included) switches an open incident back to the
logged-out remedy. A state file written by an earlier build has no such key
and reads as not selected.

A new `ibkr adapter starting` restarts the three-hour detection clock.
The Pushover page carries the title and instructions. The full message
(ntfy and the alerts issue) also carries the evidence. The three-hour sentence
appears only when a qualifying three-hour loss establishes the outage at that
firing with IBC's newest login event a completed login. With a current
unrestored loss and IBC's newest login event a completed login, but no such
firing, the body says an adapter reports a lost IBKR link that has not been
restored and names the adapters. The same holds when IBC's login lines have
rotated away (the journal holds no login event in the last 14 days) while a
qualifying three-hour loss is current and the incident already carries the
notice: the body says an adapter reports a lost link that has not been
restored and names the adapters, without the three-hour sentence, since
nothing then shows a completed login. With no current loss evidence (a
restoration, a rotated journal), it says only that the incident is still open,
that IBKR's servers were reported unreachable, or treated as unreachable while
the Gateway was starting, earlier in it and that this check shows no IBC logout, plus any continuing failure to start; no adapter is named.

For the IBKR-unreachable notice that qualifying loss lines establish, IBKR's
servers have been unreachable from a logged-in Gateway for over three hours (elapsed time, scheduled IBKR windows
included). Inside a scheduled IBKR window the adapter waits and the Gateway
healer restarts the Gateway when the window ends.
The notice names the affected accounts by the adapters with unresolved loss
evidence; it does not establish other accounts' trading status. The **Gateway
healer** acts only when an adapter stops at the end of a scheduled window,
subject to its safety gates and restart limit, and only after an exit 3 with
the restart remedy: a scheduled expiry whose close timed out exits 1, and the
healer records `other-exit` without checking hand-overs, so it may not have
run for this outage at all. Here, first read this Gateway's own healer
journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`; for an instance,
`ti-gateway-heal@ti-adapter@<account>.service.service`), not every healer's:
healers share one lock and their rows do not name their adapter. Its newest
row for this outage is for diagnosis only. A `login-problem`, `order-busy`,
`guard-unreadable` or `owner-stopped` row says why the healer stood down; for
this notice it never authorizes a hand restart.
Inside a scheduled IBKR window, wait for the healer. Otherwise stop and tell
the developer, and give them the healer's newest row for this outage.

**Do not restart the Gateway by hand for this notice**, inside a window or out of one,
and do not start or restart the affected adapters either: stop and tell the developer. No check the owner can
run by hand yet closes the cases that make a hand restart unsafe here: a healer
start queued behind an inactive unit, an adapter start earlier in the outage
than the healer's newest row, and a hand-over record that may be lost. Any of
them can let an adapter hand an order over across the restart.

Check for recovery in both journals for the affected account only.

- Boost: `journalctl -u ti-gateway.service` and `journalctl -u ti-adapter-boost.service`
- Traditional IRA: `journalctl -u ti-gateway@trad-ira.service` and `journalctl -u ti-adapter@trad-ira.service`

Only matching login, reset-wait and start-state evidence participates in Gateway
state: `Unrecognized Username or Password`, `LoginState is LOGGED_OUT`,
`Login has completed`, `login retries stopped`, `gateway-start: starting IBC`,
`gateway-start: cannot start IBC` and `gateway-start: reset wait:`.
Unrelated `gateway-start:` diagnostics do not change the state.
Only IBC's own lines are logout evidence: `Unrecognized Username or Password`,
`login retries stopped`, a `gateway-start: reset wait: login refused at` record,
and `LoginState is LOGGED_OUT` outside a start cycle (with no
`gateway-start: starting IBC` since the last completed login or IBC's last
refusal or stopped-retries line). When the newest
login event is instead a start line, the login screen of a restart still
waiting for its login, a `Login has completed` line that is not a login (below)
or the start script's `gateway-start: reset wait: interrupted by stop`, the outage still opens and pages, titled “IB Gateway:
IBKR's servers treated as unreachable (login status unknown)”, which refuses a
hand restart: the journals do not establish whether the Gateway is logged in.
An unreadable adapter journal does not suppress that page; the firing still
fails. When IBC's own logout evidence arrives later in an incident already paged
under a title that refuses a hand restart (login status unknown, or logged in
but IBKR's servers unreachable), the next firing outside a restart or
maintenance window pages it again, under the same alert, as “IB Gateway is
logged out” with its remedy, rather than at the next reminder; reminders then
count from that page. The usual waits still apply: the ten-minute grace after a
restart window or a reset night, the quiet routing of a scheduled IBKR window
(the page goes when the window closes), and Pushover's escalation delay, which
the re-page does not restart. This happens once per change: a further firing
with no change sends nothing until the reminder, and a change the other way
(logged out, then a start that leaves the login status unknown) is not paged
again but takes the new title at the next reminder. That start line puts
the incident back in the saved state that refuses a hand restart, so after a
hand restart's start line a later refused login pages “IB Gateway is logged out” again at once; a
repeated page is accepted where a missed one is not, and the start program's
refusal limit bounds the repeats. A failed send, a failed state save or a stop
at that firing repeats the page at the next firing rather than losing it.
A failing start keeps paging through the
unit-failure rule too. The logged-out page dates the outage from when it was
first observed, and says the logout itself may be newer than that: a refusal that
arrives inside an outage opened earlier is not dated from the outage's start.
The reporter reads every line that holds `Login has completed`, but counts
one as a completed login only by the healer's rule ("Gateway healer", above):
after the journal's `<time> <host> <name>[<pid>]: ` prefix, the whole message
is `IBC: Login has completed`, with IBC's own date and time stamp allowed in
front. Any other line holding the phrase, such as a quoted or negated
mention, or a line with no `<name>[<pid>]: ` before its message, is an IBC
login event that is not a completed login. As IBC's newest login event it
opens or keeps open the outage, paged as starting (login status unknown, above)
rather than logged out, and it never resolves the page or supersedes a reset
wait.
The reporter reads these lines in one go, in the order the journal wrote them,
so a clock change cannot reorder them. A reset-wait record is superseded by
any completed login written after it, whatever their dates say. It
participates only when strictly newer than the newest completed-login
timestamp too; equal or older records cannot override a completed login, even
after a backward clock change. Among the retained matching
`gateway-start:` evidence, the newest start/reset state being
`gateway-start: reset wait: login refused at` produces a reset-wait notice
only on the night it was written, from 23:40 to
that night’s first 01:00 ET, marked scheduled IBKR interruption,
with no Pushover. At 01:00 ET, or after another start state, ordinary logout
handling resumes. After a reset wait that ran to 01:00 ET, the ten-minute grace
counts from 01:00 ET, so the unit's own retry at 01:00 has time to log in
before a logged-out page; a login, or another start inside the night, ends
that and the grace counts as usual. An `interrupted by stop` line ends the wait. Gateway outages retain the ten-minute detection grace,
counted after the restart windows in `/etc/trend-investing/gateway.env`:
five minutes before to 45 minutes after the nightly restart (23:40–00:30 by
default), and five minutes before to 30 minutes after the Sunday cold restart
(08:55–09:30). The IBKR schedule is a separate paging rule. The incident record
is `host-gateway.json` in `/var/lib/trend-investing/reports/`.

**If the Gateway state could not be saved.** The check reports the write
error and the reporter still sends any page due. If the last save before
a page fails, its title starts “State not saved. Acknowledge by hand.” Acknowledge
each Pushover emergency with that warning. The reporter cannot cancel an
emergency whose receipt it lost. If the Gateway logs in before any delivery
is saved, you may get no all-clear. An all-clear can itself repeat until a
save works. After a completed login, the all-clear (the GitHub issue's close
and the Pushover cancel) waits for the first save that holds the login: while
no save works, the issue stays open and a sounding Pushover emergency keeps
sounding, so acknowledge it in the Pushover app. These limits apply to an
incident the restart count alone opened as well: if no write of it survives,
a later page of the same outage can be classed afresh.

If the reporter cannot save the outage start, it pages without the ten-minute
grace or any duration set in `TI_ESCALATE_AFTER`. The default `session`
setting still waits for a nearby session. Restart windows, maintenance holds
and scheduled IBKR quiet periods still apply. If a scheduled window is
removed or a reset wait ends early, the reporter moves the saved end time
back to the first check that finds the hold has ended, and a
`TI_ESCALATE_AFTER` duration counts afresh from that check. Detection grace,
the default `session` setting and any later window or hold still apply.

If the reporter cannot save the first restart baseline or replace a
missing, invalid or reset count, the firing fails with the
`reporter: write state` warning. Without a saved baseline, the restart
rule cannot detect a Gateway that keeps failing to start until a save
succeeds. Check the unit by hand with `systemctl status ti-gateway.service`
(or `systemctl status ti-gateway@trad-ira.service` for the IRA).
The failed save alone raises no page. Any unresolved outage stays open
and any due page still goes out. A failing start may take longer to
clear if the reporter cannot save quiet samples.

A page can repeat at every eligible check until the reporter saves that
channel's delivery. From the saved delivery time, reminders return to once
an hour or once per escalation period if longer, even after a reporter
restart. Saving the start alone gives no evidence that a channel took the
page. See [Paging invariant](alerts-and-dashboard.md#paging-invariant).

**After a clock step.** If the server's clock is set back, or you restore
an account's reporter file from a later time, a channel's saved start time
can hide new alerts as history. When the reporter loads that file it checks
every channel, even one set aside or left out of `-channel`. A start time
even slightly later than either of the firing's two clock readings is
reset to zero.
The reporter logs one note without channel names. Zero keeps the channel
on record and lets it receive missed alerts from the whole current log,
including refusals between the step and the firing. Old alerts the channel
never took can arrive too, each once, acknowledged Halted and Degraded
incidents included (an emergency on Pushover). Saved delivery keys still stop
resends. If the channel still needs its state-at-start page, the reporter
sends it when there is something in force. See "The delivery rules" in
[Where alerts go](alerts-and-dashboard.md#where-alerts-go).

If a channel's last send time is ahead of the clock, the reporter moves
it back to the earlier of the two clock readings. The repeat interval
starts there. For example, if the reporter reads 9:00 and the saved send
time is 10:00, a 30-minute reminder is due at 9:30. The reporter logs one
note for all the send times it moves, without naming channels. It leaves
the reporter's own bookkeeping times alone: escalation and observed clocks,
maintenance holds, and its handled, run and reminder records.

The reporter saves the corrections before sending anything. If that write
or either disk flush fails, the reporter still uses the corrected start
time, so a refusal logged before the old start time still reaches you.
Until a save succeeds, a reminder whose send time was moved is due
immediately under the usual paging rules.

No alert is held back if this or any other write of the reporter file
before or between the account's alerts fails (an expired
receipt pruned, a channel added, a records set-aside ended, a history
forget, a paging-delay clock, a delivery record), even one between two
channels of the same alert. From then on, the account's alerts and the
state-at-start page of that firing, on every channel sent them after the
failure, have titles starting "Reporter state not
saved." and bodies that say a write to the state file failed. The firing
fails without pinging the outside heartbeat, and the unit's failure hook
pages separately, subject to maintenance, an earlier page for the same
failure and a working channel. Check the reporter's output and the state
folder's free space and permissions. An alert sent by such a firing may
arrive again at the next one, since its delivery was not recorded.

A firing that stops early because every delivery channel is unavailable,
or because `run.env` is there but cannot be read, still loads an existing
reporter file, corrects start and send times ahead of its clock reading
and saves the changes. It sends nothing, records no delivery and never
creates a missing file. Its error names any correction it cannot save or
file it cannot read. A zero already in the file has its folder flushed to
disk again, both at such an early stop and before the first delivery of a
normal firing, so that a power cut does not bring back the start time it
replaced. This is a known limit, not a guarantee: a flush that succeeds is
the best evidence the reporter has, and a disk that misreports a flush can
still lose the rename and bring the old start time back. If that flush
fails before delivery, every alert still goes; the account's alerts and the
state-at-start page have titles starting "Reporter state not saved." and bodies
that say why, while the Flex-expiry, unit, clock, Gateway and daily-summary
pages of the same firing are not marked. The firing fails without pinging
the outside heartbeat.

Run the reporter by hand only as `ti-trader`. Any run may now rewrite the
reporter file, and a file owned by another user stops every later firing
with "read state" before it sends anything.

What can still undo a correction:

- A stop before the first save, a flag or configuration error that ends
  the firing before it loads the file, or a stop during the unit checks
  leaves the old start time. Once the clock catches up it looks valid
  again. Check the log for missed alerts.
- A folder flush that fails, followed by a power cut, can still undo the
  zero.
- The same limit of a disk that misreports a flush applies to the flush
  before the reporter closes account issues for forgotten or acknowledged
  alerts, ended information alerts, Flex and the summary-channel notice
  (alerts-and-dashboard.md, "How an issue closes"). Such a disk can lose
  the rename after the issue is closed.
- A flush that hangs (a stalled disk) holds every page, at every firing
  while a zero is on record, until the unit's 4-minute stop, the same as
  the reporter's other writes before delivery. The failure hook's record is
  on the same disk and may hang too; then the outside heartbeat, with no
  ping, is what pages.
- A correction that cannot be saved leaves the old start time on disk;
  the alerts still go, marked, but once the clock passes that time an event
  logged after the failed firing and before it is hidden. Check the log.
- A channel added at a firing whose first save fails gets no start time on
  disk, so the next firing gives it a later one. Events logged between the
  two firings are history for that channel only. Check the log.

**Gateway journals and outage timers** have separate rules. After a
backward step the journals can hold lines dated later than the time now.
The reporter treats a line dated more than two minutes ahead of
its own clock as written before the step, and lets it hold a Gateway incident
open but never close one or postpone it. Two minutes is the same allowance the
Gateway's start program gives a refusal ahead of the clock, and covers a line
written while the reporter is reading the journals. In practice:

- a completed login, or an adapter's restored link or reconciliation, dated
  ahead is not recovery: an open logged-out page stays open until a login or
  restoration dated at or before the present time shows up, or until the
  clock catches up with the line;
- a logout, refusal or IBC start dated ahead still counts at once, since it
  is the newest event in the journal whatever its date;
- a link loss dated ahead does not start the three-hour clock; the clock runs
  from the earliest loss not dated ahead, and the loss holds an open page
  open;
- a reset-wait line dated ahead never quiets a page and holds an open page
  open, but does not open one by itself;
- an "Existing session detected" line dated ahead is noticed once its time is
  reached, and later real ones are still noticed;
- a reset-wait line written before the step and followed by a real login is
  superseded by that login, so no outage opens when the clock reaches its
  date.

The reporter also checks its Gateway records. If the time it saved as
the start of an open outage is ahead of the clock, it counts the outage from
now instead and says so in its output ("stored times were up to ... ahead of
the clock (the clock stepped back by at least ...); the outage's stored start
... was ahead of the clock", with how far they were ahead, so a correction of
under a second reads as one). If the corrected start cannot be saved, the
reporter skips grace and any escalation delay as above. If saved, the
ten minutes count from the first check following the step (up to five
minutes later), and a real login after the step resolves it. Grace already
counted before the step is lost. An outage five minutes into grace waits
the full ten minutes again. A configured escalation delay runs alongside
grace from the corrected observation, subject to the IBKR schedule. The
saved start also determines which logins count as recovery. Backdating
it to preserve grace could let an earlier login close a real outage.

If an outage was already paged, the times it was sent to each channel (ntfy,
Pushover) are moved back to now in the same way, with a note saying how far
they were ahead. A channel whose corrected time cannot be saved is due
at once under the paging policy. Once saved, the usual reminder interval
counts from the correction. A successful save during routing or after
one channel sends applies immediately to every channel still waiting,
even one that is ineligible. A delivery time during reset night alone
cannot show that logout grace already passed. It could be a reset notice,
which uses the same incident key and goes out without that wait. In that
case the reporter waits out any remaining logout grace before paging.
Without a time correction, a page sent at 18:10 before the
clock stepped from 18:20 back to 17:25 would not be repeated until the clock
read 19:10, nearly an hour late. Inside a scheduled IBKR window (see
`ibkr-maintenance.json`) the reporter deliberately holds an outage's
escalation until the window's end, a time ahead of the clock; that is not a
clock step, says nothing, and is left alone.

If the point up to which the reporter has
noticed "Existing session detected" lines is ahead of the clock, it moves that
point back to now, so a real dialog after the step is noticed; the dialog from
before the step may then be noticed a second time, which is the safe side.

A clock step can delay recovery and restart the waits for the first page.
To clear the incident sooner, correct the clock (see "The clock", above).
The next real login or restored link resolves it. A line dated far in the future (a wildly wrong
clock) keeps the page open even after the clock is corrected, until the clock
reaches its date or the line rotates out of the journal: the reporter reads
the last 14 days, and a line dated in the future always falls inside them.

If two reporters check the same Gateway at once (only when one is run by hand
with the same `-gateway-state` as the timer's), the second skips its check and
says so in its output ("check skipped: another reporter holds the lock"); the
next firing, five minutes later, checks again.

Install the non-secret policy for **both** the timer and the unit-failure hook:

```sh
sudo test -e /etc/trend-investing/reporter.env || sudo install -m 0644 deploy/etc/reporter.env.example /etc/trend-investing/reporter.env
# Install the shared adapter/reporter schedule only if it is not already configured:
sudo test -e /etc/trend-investing/ibkr-maintenance.json || sudo install -m 0644 deploy/etc/ibkr-maintenance.json.example /etc/trend-investing/ibkr-maintenance.json
```

Edit `TI_ESCALATE_AFTER` in `reporter.env`; `0` preserves immediate paging
outside scheduled windows. Both entry points read the file on each invocation,
so no systemd unit edit or daemon reload is needed. The process environment
can override the file; `TI_REPORTER_CONFIG` selects another policy file and
`TI_IBKR_MAINTENANCE_FILE` selects another schedule. Do not put credentials in
this file. A malformed schedule or delay fails the firing and disables quieting
for that firing, preserving immediate safety delivery. A missing schedule
means no windows. The shipped example gives daily 23:40–01:00,
Saturday 00:00–24:00 and Sunday 00:00–14:00 America/New_York, merged into
one weekend window from Friday 23:40 to Sunday 14:00. Retain owner edits when upgrading.

**The retry is bounded.** IBC 3.24.2 has no setting for a refused login: its
user guide and `config.ini` cover only the second-factor timeouts and
`LoginDialogDisplayTimeout`. The Gateway's start program (`ti-gateway-start`, run by `start-gateway.sh`) reads IBC's output for
the refused-login dialog. Between **23:40 and 01:00 America/New_York**, a
refusal can be treated as IBKR's nightly session reset, usually around 00:10 ET
and sometimes longer on Friday nights. There are **at most 4 uncounted reset refusals in any rolling 24 hours**,
then the **three counted refusals** stop retries: at most seven refused attempts in any rolling 24 hours
without an accepted login, below the assumed lockout at ten. The counted limit
can be lowered, but cannot be configured above three. The fifth reset refusal
counts even before 01:00 ET. The repeated 01:00 hour on the autumn DST night is
outside the reset window; the cutoff is the first 01:00 America/New_York.

Before cleanup or journal output, the window file records the reset wait's
end time and the timestamps of consumed reset allowances, retaining the
provisional attempt. Allowances expire individually after 24 elapsed hours;
a new calendar night, an idle unit, or either DST change never renews them.
A header written by an earlier build, without the timestamps, is refused as
malformed (exit 77): delete `/var/lib/ti-gateway/login-failures` and start the
unit; nothing is migrated.
The program kills IBC's own process group and polls until it is gone, with a
bounded deadline, before draining output or relaunching. If the group cannot be
confirmed gone, retries stop with 77 and the attempt stays counted. Only when
returning the reset outcome does it remove that start's provisional attempt;
older attempts stay counted. It waits up to 15 minutes, capped at 01:00 ET.
Before sleeping, the journal reports the actual remaining duration and deadline:
"gateway-start: reset wait: login refused at HH:MM ET inside IBKR's nightly reset hour;
waiting Nm until HH:MM ET (consumed reset allowances M of 4 in 24h)". At 00:58 this is 2m until
01:00 ET, not 15 minutes. Durations round up to whole minutes, or whole seconds
under a minute; deadlines include seconds when needed. Cleanup that crosses
the cutoff reports 0s; the
next start is counted. A stop during the wait logs
"gateway-start: reset wait: interrupted by stop". A restart or crash **resumes the remaining wait**
before another IBC launch; a crash before the final discount keeps the attempt
counted as well. The label reports consumed reset allowances, since an
interruption or crash can leave both an allowance consumed and its attempt
counted. Journal errors and output drain timeouts cannot skip the wait. A
permanent safety stop (exit 77, including untrusted IBC output) outranks a reset
retry and retains the attempt; any persisted cooldown remains on disk.
A persisted wait is honoured only when its refusal lies in a 23:40–01:00 ET
night and its deadline is the 15-minute-or-cutoff one the rule would have set.
A refusal up to two minutes ahead of the clock (an ordinary time correction)
keeps its deadline, which can only lengthen the wait; one further ahead, an
inconsistent pair, a history that does not account for its refusal, or a
clock that has stepped back past a recorded refusal while IBC ran, all stop
the unit with exit 77 and leave the file for you to inspect: correct the clock
or delete the file, then start the unit.
An accepted login clears counted attempts, but preserves rolling reset
allowances, expired ones too (the Gateway healer paragraph above says what that keeps
blocked). The deadline is wall-clock time from the file: when the timer ends
before the clock reaches it (the wall clock stepped back during the wait; the
timer itself runs on the monotonic clock), the program journals "gateway-start: the reset
timer ended … before the recorded deadline … ET; waiting the rest" (the
shortfall rounded up to whole seconds) and waits
again; a clock that has by then stepped back more than two minutes past the
recorded refusal stops the unit with exit 77, as above. The unit is
`Type=simple`, with no explicit `TimeoutStartSec` or watchdog: its start is
complete before the wait, so no readiness notification or timeout change is
needed. This changes the retry bound's treatment of resets; the separate
logged-out page timing above still applies.

Outside that reset window, on the first refusal of a run it stops its own
`xvfb-run` process (SIGTERM, then SIGKILL after 15 seconds; systemd ends the
rest of the unit's processes when the program exits) and lets systemd start it
again 30 seconds later. IBKR's documentation says "After ten failed login
attempts in 24 hours, your Portal log in will be disabled" (IBKR Guides, "Log
In and Log Out", ibkrguides.com/clientportal/gettingstarted/login.htm; the
FAQ "Troubleshooting client portal login failures", article 1132, says the
same). That is the Client Portal login; IBKR publishes no separate figure for
the Gateway's, so the program assumes the same. It counts attempts: every
start of IBC is one, written to disk before IBC is launched, whether or not IBC
got as far as a login (a start that fails, such as a missing `xvfb-run`, costs
one too); the nightly reset exception above removes that start's attempt
only after confirmed cleanup, when returning the reset outcome. A completed login, or IBKR's prompt for the second factor (which
means the password was accepted), clears the count; a refusal after such a login
in the same run is a new counted attempt unless a reset exemption remains,
written when it is seen (if the program dies between seeing it and writing it,
the next start counts anyway; this accepted-login relogin edge can add one
refusal outside the pre-launch accounting). The rolling reset allowance is separate:
at most 4 uncounted reset refusals in any rolling 24 hours, then the three counted refusals. Three
attempts (two retries) within 24 hours stop the unit and do not restart it
(exit code 77); a start while 3 still count refuses at once with "login retries
stopped" without touching IBKR. Every actual IBC launch is provisionally counted, including your own
`systemctl restart ti-gateway`, a reboot or a second-factor timeout. Restarting
during a persisted reset wait resumes it without launching IBC or consuming
another attempt. A qualifying reset refusal can discount its launch only as
described above. A counter file it cannot
read, trust (invalid attempt times or reset metadata) or write also refuses, since an unknown
history cannot authorise another try; so do IBC output that ends while IBC
runs and a line over 64 KiB. The count is the file
`/var/lib/ti-gateway/login-failures`. A journal that errs or takes nothing for
30 seconds stops IBC with exit 75, so systemd starts it again: that restart
counts as an attempt unless the durable reset policy applies. A journal wedged
while IBC runs cannot lift either bound; so does an output reader that makes no progress after IBC ends, or that has not
finished 65 seconds (2 x the journal bound + 5 s) after IBC ends: it delivers what
it can within those bounds, then exits 75 (a durable reset outcome takes precedence over restartable failures), and what is left (a late line of an
orphan, lines still buffered) is dropped.
Failed logins you make on IBKR's website, or with the wrong paper password
elsewhere, count against IBKR's 10 too, which is why the program stops at 3.
A start whose IBC command or display wrapper cannot be launched exits 70, which
systemd retries every 30 seconds until the 3 are used (it counts). A stop signal interrupts even a blocked renderer, with bounded cleanup of
its own process group before the supervisor exits. A renderer
that cannot run, or whose output the journal will not take, stops the start
before any attempt is counted (exit 70, or 75 for the journal): systemd retries
it 30 seconds later, and it never reaches 77. systemd itself bounds that loop: it
allows three starts of a Gateway in ten minutes, then leaves the unit failed,
which pages as a failed unit. The same limit ends a login that cannot be
staged before the start (a missing or empty login file, the wrong trading mode,
a bad selector). Your own starts count towards it too: if `systemctl start` says the
start request was repeated too quickly, run `sudo systemctl reset-failed
ti-gateway`, then start it again. A slower start loop is seen through systemd's restart count: every firing the reporter asks
systemd for its Gateway's restart count and state (`systemctl show`),
and keeps a baseline: the restart count when the unit was last seen quiet (active,
with the count unchanged) at two firings in a row. It counts the Gateway as
logged out when the count stands 3 or more above that baseline: a
loop that restarts at least every ten minutes never lets the baseline move. That holds by
construction: the longest cycle of a failing start is 155 seconds with the
default settings, and `TI_GATEWAY_SINK_TIMEOUT` and `TI_GATEWAY_STOP_DEADLINE`
are capped at 60 seconds, which keeps the worst cycle under six minutes. A fall in the count (a start
by hand, `reset-failed`) re-bases and counts as neither. The usual 10 minutes
outside the restart windows then page you. An outage the restart count alone
opened is titled “IB Gateway: IBKR's servers treated as unreachable (login status unknown)” at
every page and reminder, whatever a later sample shows and even over the
IBKR-unreachable wording: the journals never said why the Gateway is out, so
do not restart the Gateway or start its adapters by hand. Read only this
Gateway's healer journal for diagnosis, then stop and tell the developer.
Two good firings in a row with the unit active and no new restarts end the
start loop (a firing where systemd could not be asked breaks the streak),
but never close the incident, even if nothing has paged yet: with a silent
journal that is all the reporter can tell, not that IBKR has accepted the
login. A start loop that ends within one firing interval still pages the
refusal and reminds of it. Once the loop has ended, the incident closes as any
other, on a completed login or a restored or reconciled link at or after its
start (or your skip). A login completed before the incident's start cannot
close it: it stays open until a later completed login, or a restored or
reconciled link. A lost link alone keeps the refusal. Only IBC's own logout or refused login
hands the incident to the logged-out remedy above; if the loop had already
ended, that is a new outage: its start moves to that observation, so older
recovery cannot close it, and its own first page skips the ten-minute grace
and the paging policy's escalation delay, and so does its retry when a send
fails or the reporter stops before it goes (restart windows, maintenance holds
and the policy's quiet routing still hold it). The waiver covers only the
grace and delay counted from the hand-over itself. Any restart window the
outage runs into (open at the hand-over, opening before the page goes, or
opening after it) and a reset night's end bring the ten minutes back, counted
from the window's or night's end: a refused login at 23:50, inside the nightly
restart window, pages at 00:40, and a reminder of an evening hand-over that
falls due inside that window also waits until 00:40. A
scheduled IBKR window open at the hand-over, or one that opens later, brings
the escalation delay back, counted from the window's end, for Pushover's first
page and also for its reminders when the hand-over's page already reached
Pushover (ntfy and the alerts repository resume when the window closes). An
outage the journal evidenced from its first observation (a refused login, a
login screen, a lost link) keeps the journal's wording and remedy. This does not depend on the journal, so the 10-minute promise holds
even when the journal takes nothing; a single restart pages nothing. If
`systemctl` itself fails, a page the journal evidences still goes out and the
failure is the firing's error.
Each such start logs "cannot start IBC", as does every exit that leaves the
unit down without contacting IBKR (the renderer's 64, 65 and 78); the health
check reads that line as an outage when the journal works, paged as starting
(login status unknown), not as logged out ("The Gateway is logged out"). The reporter also
samples both Gateways as it does the engines and the adapters, so a unit
that is failed and stays down pages at its next firing as a failed unit ("A
failed unit").

**What you do when paged for a logout.** If an IBKR-unreachable notice is
open for this Gateway, stop and tell the developer. Do not follow these steps.

1. Check `sudo ti-gateway-login`, then try that login on IBKR's website. If it is refused, the
   password changed or the login is locked: fix it there (IBKR phones, not
   this program), then check `sudo ti-gateway-login` and edit that login file
   (for `joint`, `sudo ti-secrets edit ibkr-login-joint.env`) if its password changed.
2. Never stay logged in anywhere else with the selected username (the app, the
   website, another Gateway): a second session makes IBKR log the Gateway
   out. The Gateway is set to take its session back and page you ("When
   another login takes the Gateway's session", above), but do not rely on it:
   log out of those.
3. `sudo rm -f /var/lib/ti-gateway/login-failures` if the page or the
   journal says retries stopped or the count cannot be trusted, then `sudo systemctl restart ti-gateway` and
   approve the phone prompt if one comes. Check `journalctl -u ti-gateway`
   shows `IBC: Login has completed`. The page resolves within 5 minutes.

If the page names the Traditional IRA's Gateway (`trad-ira`), the steps are the
same with its own names: `ti-gateway-login` does not apply, its login file is
`ibkr-login-trad-ira.env` (`sudo ti-secrets edit ibkr-login-trad-ira.env`), its
counter is `/var/lib/ti-gateway-trad-ira/login-failures`, and you restart
`ti-gateway@trad-ira` and read `journalctl -u ti-gateway@trad-ira`. Deleting
the joint Gateway's counter does nothing for it.

## The server's own guard on the Gateway's ports

The Gateway listens on every interface (`*` or `0.0.0.0`), even though only
the server's own adapters should connect. The server drops TCP traffic to
ports 4001–4004 unless it arrives on loopback (`lo`). This covers IPv4 and
IPv6, independently of Tailscale's access policy and IBC's
`AcceptIncomingConnectionAction=reject`, which stays in place.

The guard covers only 4001–4004, so a Gateway on any other port would be open
to the network, and an adapter pointed at one would be talking to an unguarded
Gateway. Both refuse to start instead: the
Gateway's settings step stops with `render-ibc-config: API port … is outside
the guarded ports 4001-4004`, and an IRA adapter's port check with `adapter
port check: … is outside the guarded ports 4001-4004`. The remedy is to put
the port back ("The Traditional IRA's Gateway", above), not to widen the
guard; a change to the guarded range must change the guard, the Gateway's
settings step and the adapter's port check together.

Tailscale's input rules can accept tailnet traffic before ufw sees it, so
ufw's denies alone do not close these ports. The separate nftables table
`inet ti_gateway_guard` runs on input at priority -10, before the usual
filter priority 0. A drop in any nftables base chain is final: an accept in
Tailscale's other chains cannot override it. The table touches only these
TCP ports; ufw's denies remain a second layer.

Run `sudo deploy/provision.sh firewall` after Tailscale is signed in. It
refuses to proceed without `nft` (install Ubuntu's `nftables` package if
needed), installs `/etc/nftables/ti-gateway-guard.nft`, enables
`ti-gateway-guard.service`, loads the table directly with `nft -f`, and starts
the service if it is not already active. The `services` step also installs
and enables the guard before installing the Gateway units. The service
loads the table at each boot; both Gateway units require it to succeed
before starting. Rehearsals and the
Mac-mini container skip firewall provisioning. An ufw reset does not remove
this separate table. Do not flush the nftables ruleset or delete the table;
if it is removed by hand, restore it with
`sudo nft -f /etc/nftables/ti-gateway-guard.nft`. Stopping the guard service
leaves the table in place. Never stop or restart ti-gateway-guard while a
Gateway runs, because both Gateways require it and would stop with it.
Reload rules with `sudo nft -f /etc/nftables/ti-gateway-guard.nft`, never by
restarting the unit.

**Installing the guard on a running server.** Run
`sudo deploy/provision.sh services` from a checkout of the merged commit,
following the prerequisites in [Installing a build](#installing-a-build),
the usual path for installing merged builds. This installs and loads the
guard before installing the Gateway units and restarts no Gateway. Both
Gateways keep running and take the new dependency at their next start.
Alternatively run `sudo deploy/provision.sh firewall` to re-apply ufw and
upgrade the guard and Gateway units. Both paths install the guard and the
Gateway units with their new dependency; neither restarts a Gateway. Then
check with the owner checks below.

As the owner, check:

1. `sudo nft list table inet ti_gateway_guard` shows the input hook at
   priority -10 and `tcp dport 4001-4004 iifname != "lo" drop`.
2. `systemctl status ti-gateway-guard --no-pager` shows `active (exited)`.
3. `ss -ltnp | grep 400` shows the logged-in Gateways listening. A wildcard
   address is expected on this server; check the table rather than trying to
   change the listening address.
4. Confirm the adapters still connect to `127.0.0.1` and their logs show no
   connection loss: `sudo journalctl -u ti-adapter-boost -u ti-adapter@trad-ira
   -u ti-adapter@roth-ira --since '10 minutes ago' --no-pager`.
5. From the Mac, `nc -vz -G 5 trend-investing-1 4002` must time out
   while the Gateway is listening. This Mac probe is also blocked by the
   Tailscale policy; the nft listing shows the server's own guard.

## Closing the Gateway's ports to your other devices

Tailscale lets every device on your tailnet reach every port on the server
unless a rule says otherwise. The server's nftables guard above closes the
Gateway's ports independently; the tailnet policy adds protection before
traffic reaches the server.
The Gateway's API ports (4001 live, 4002 joint paper, 4003 the Traditional
IRA's, 4004 reserved for the Roth's) should be reachable from the server alone. Tailscale's access rules are enforced before traffic reaches the
server, and the policy admits three other ports only, so they close those ports to your Mac, your phone and any device you
add later. Do this before the Read-Only API is turned off (first-paper-order
runbook, B4 step 2). Keep both the server's nftables table and the Gateway's
`reject` setting in place as well.

The policy is `deploy/tailscale/policy.hujson`. It lets your own devices reach
each other, and reach the server on three ports only: 22 (SSH), 443 (the
dashboard, which `tailscale serve` publishes) and 2586 (your ntfy server). The
Mac mini (the alert triage job) is tagged `tag:trend-mac-mini` and may reach
443 only. It keeps Tailscale's default SSH rule for your own devices, and adds
one for the tagged server, so `ssh ubuntu@trend-investing-1` keeps working as
ubuntu (the server joined with `tailscale up --ssh`). A device with a tag stops
belonging to a user, so the tagged server is not covered by the rules for your
own devices; it has its own.

The server's public SSH port is closed, so Tailscale is your only way in. Take
these steps so you cannot lock yourself out:

0. Open the Tailscale admin console in your browser and keep it open, with
   `deploy/tailscale/rescue.hujson` to hand. That is your protection: pasting a
   policy there does not depend on SSH. An open SSH session is not: every login
   to the server is a Tailscale SSH login, and Tailscale ends a session the
   moment a policy change revokes the access that allowed it, so it dies in
   exactly the case it would be meant to cover. Open one only for convenience.
1. In the Tailscale admin console, open **Access controls** and replace the
   policy with the contents of `deploy/tailscale/policy.hujson`. The default
   policy allows everything; replacing it is the point. If you added rules of
   your own, merge them in by hand, and keep nothing that admits
   `tag:trend-server` on any port but 22, 443 and 2586. Save. What changes: the
   allow-everything rule is gone, and the policy now defines the two tags. The
   server is not tagged yet, so it is still one of your own devices: your
   devices can still reach it on every port the server itself does not close,
   and SSH to it still works (the default SSH rule is kept). The Gateway's ports are not
   closed until step 2.
2. Open **Machines**, find `trend-investing-1`, choose **Edit ACL tags** and add
   `tag:trend-server`. Save. What changes: the server leaves your own devices
   and the policy's rules for the tag apply to it, so 4001 to 4004 are closed
   to your devices. Its row in the machine list no longer shows you as its
   owner; that is expected. The Mac mini is not tagged yet (the alert triage job
   is not set up), and the policy's lines for `tag:trend-mac-mini` do nothing
   until it is; it is tagged when that job is set up
   (`docs/runbooks/mac-mini.md`, "2. The alert triage job").
3. Open a NEW terminal and check `ssh ubuntu@trend-investing-1` logs you in.
   If it does not, paste
   `deploy/tailscale/rescue.hujson` into Access controls (below) and try again.
4. Still in **Machines**, choose the **...** menu on `trend-investing-1` and
   **Disable key expiry**. Tagging in the console does not change a key's
   expiry: if it was on when the server joined, the server leaves the tailnet on
   that date and SSH, the dashboard and ntfy all go dark with the public door
   closed. Never re-authenticate the server as a user (`tailscale up` signing in
   again): that drops the tag, and the rules above stop applying to it.
5. From the Mac, check each of these:
   - `ssh ubuntu@trend-investing-1` logs you in (in the new terminal).
   - The dashboard address still opens in a browser.
   - The ntfy app on your iPhone still receives a test message (server manual,
     "Your own ntfy server", step 5).
   - `nc -vz -G 5 trend-investing-1 4002` fails. With Tailscale filtering, a
     blocked port is not refused, it simply times out, so "timed out" is the
     right result. (The server's port guard gives the same result, so this
     alone does not show that the policy works.)

**If SSH stops working**, do not restore the previous policy: the default
policy has no SSH rule for a tagged server, so it would not bring SSH back.
Open the admin console's Access controls page, paste the contents of
`deploy/tailscale/rescue.hujson` and save, then try `ssh ubuntu@trend-investing-1`
again. The rescue policy restores SSH and nothing else: it grants the same
ports as `policy.hujson` (22, 443 and 2586 to your devices, 443 to the Mac
mini), so 4001 to 4004 stay closed, and its SSH rules are the most permissive
safe ones (your devices as ubuntu or root, with no re-check on the server).
Paste `policy.hujson` again once you have found the cause.

## What you start by hand

- **Once:** create the instance, join Tailscale (`sudo tailscale up --ssh`),
  close the public door (`provision.sh firewall`), enter the IBKR login and
  the secrets, start the Gateway the first time and approve the phone
  prompt (`docs/runbooks/lightsail-deployment.md`).
- **Every engine start**, after a crash or not: write `run.env`, and for a
  fresh run an approval, then `sudo systemctl start ti-engine@<instance>`
  ([restart](restart.md)).
- **The adapter**, after its engine: `sudo systemctl start ti-adapter-boost`
  ([paper trading](paper-trading.md), "Starting the adapter"); an IRA's, after
  its engine and warm-up: `sudo systemctl start ti-adapter@trad-ira`, then the
  same-day probe ([IBKR adapter](ibkr-adapter.md), "The same-day probe").
- **Once per run of each account:** the data job's warm-up, after the engine has
  started once ([market data](market-data.md), "The one-time warm-up").
- **The first dry-run day, in order:** [the first dry-run day runbook](../runbooks/first-dry-run-day.md).
- **After every boot:** `sudo ti-unlock`, then `sudo systemctl start
  ti-gateway@trad-ira`, and approve a Gateway's phone prompt if one comes
  ("Unlocking the secrets after a boot").
- **Once per account:** the Flex reader's timer, `sudo systemctl enable --now
  ti-flex@<account>.timer`, after its secrets are filled in
  ([first dry-run day](../runbooks/first-dry-run-day.md)).
- **Every Sunday:** approve a Gateway's phone prompt if one comes. The joint
  Gateway logs in again at 09:00 and the Traditional IRA's at 09:20.
- **Installing a build:** follow [Installing a build](#installing-a-build)
  for the server’s installation method. On a services-managed server, copy a
  fresh `dist/` including `BUILD` and run `sudo deploy/provision.sh services`.
  On a ti-release-managed server (`releases/current` exists), install the
  build with `ti-release`. Services still installs units, settings and
  `ti-data`. Install a new data job build only with
  a fresh engine run, or after checking it reproduces the current run's files.
- **The dashboard on the tailnet:** `sudo tailscale serve --bg 8088`, the
  port its unit listens on.

## After a reboot

Run `sudo ti-unlock` and type the passphrase: until then nothing that needs
a secret starts ("Unlocking the secrets after a boot"). It starts the joint
Gateway only; start the Traditional IRA's with `sudo systemctl start
ti-gateway@trad-ira`. Approve a phone prompt if one comes. The dashboard starts
by itself; the timers of the data jobs, the reporters and the Flex readers run
at their next firing after the unlock. **Every engine and every adapter stay stopped.**
A reboot is not a crash, so each engine's next start is a fresh run you
approve ([restart](restart.md)). Schedule reboots for a Sunday, after the
cold re-login, so one phone prompt serves both.

If no IBKR phone prompt arrives, check `systemctl status ti-gateway-guard --no-pager`: a failed guard keeps both Gateways stopped and pages "ti-gateway-guard.service failed"; reload it with `sudo nft -f /etc/nftables/ti-gateway-guard.nft`, then `sudo systemctl start ti-gateway-guard` and start the Gateway with `sudo systemctl start ti-gateway`.

## Reading the logs and the kill switch on the server

`journal-query` and `operator` are installed on the server, in
`/usr/local/bin`. Run `journal-query`, which only reads, and `operator
approve` as the engine's user, `sudo -u ti-trader ...`. Run the
instructions (`operator kill-switch`, `rebalance-cleared` and `acknowledge`)
as `ti-operator`, the user that writes them: `sudo -u ti-operator operator
...`. The provisioner creates `ti-operator` (a system user with no login
shell, in the engine's group `ti-trader`) and each account's operator inbox,
`/var/lib/trend-investing/engines/<instance>/operator`, owned by `ti-operator`
in the group `ti-trader`, mode `0750`; the engine unit passes it, so `sudo -u
ti-operator operator kill-switch -inbox
/var/lib/trend-investing/engines/<instance>/operator ...` is read by the engine
before its next input ([operator](operator.md), "The operator inbox"). The
engine reads the inbox through its group and cannot write it, and the
adapter, the data job, the reporter and the dashboard, which also run as
`ti-trader`, cannot reach it (each unit's `InaccessiblePaths=`) and can write
nothing under `/var/lib/trend-investing/engines`, so no unit that reads data
from outside can write an instruction ([operator](operator.md), "Who can
write an instruction"). The engine checks the inbox's owner and mode each
time it starts: it refuses to start if the folder is missing, if its group
or others can write it, if others can read it, if root or the engine's own
user owns it, or if the engine cannot list the folder or read a record in it
(for instance, its group is not one the engine's user is in). So a container or any other host that runs
the engine (the Mac mini's) must create it the same way: owned by whichever
user that host's engine does not run as (on the server, `ti-operator`), in a
group the engine's user is in, mode `0750`. The recorded switch only works while the engine
runs; a recorded switch can also have been refused, so [check that it was
accepted](operator.md#checking-the-switch). To stop the program trading
outright, **stop the adapter first** (`sudo systemctl stop ti-adapter-boost`,
or `ti-adapter@trad-ira` for the Traditional IRA), because it can still send an
order the engine has already released, **then the engine** (`sudo systemctl stop
ti-engine@<instance>`), as [engine](engine.md#your-instructions-while-it-runs)
says. An order the engine released that the
adapter has not sent is never sent by the fresh run you start next: its adapter
stops at start naming the earlier run's input ("awaits its reply from an
earlier engine run"), which you settle with the relay's `resolve --run-ended`
command, run on the adapter's machine ([paper trading](paper-trading.md), that
row). For an order refused before "about to send", follow
[expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal).
An order outside a hard limit, or one IBKR cannot accept as written,
needs `retire`. Ordinary expiry needs no
command. Cancel anything already at IBKR in IBKR's own app.
  Do not treat stopping the Gateway (`sudo systemctl stop ti-gateway`) as a
  kill switch: it only delays. An order the engine has released waits in the
  adapter and goes out once the Gateway is back the same day, more than 5 minutes before that session's close (from then on
  the adapter retires the order: [order lifecycle](order-lifecycle.md), "An order IBKR can never accept"), and an order already at IBKR keeps
  working until you cancel it in IBKR's app.

## A failed unit

The engine, the adapter, the reporter, the Gateways, the data jobs, the Flex
readers, the memory sampler, the CPU steal check, the network watchdog and the Gateway port guard each name
`ti-unit-failed@%n.service` in `OnFailure=`. When one fails, systemd starts that unit under the failed
unit's name (for the engine, `ti-unit-failed@ti-engine@boost.service.service`;
the rehearsal starts it under a real systemd), which runs `ti-reporter
notify-unit-failed <unit>`: one urgent page on your own ntfy, on Pushover when the paging rules below allow it and, once its token and repository are filled in, in the private alerts repository, naming the unit, the reason (cleaned of addresses, account numbers and
secrets) and the manual row to read. ntfy and the alerts repository have it
usually within a minute of the stop, not after two sessions of silence.

The hook unit has 4 minutes to finish (`TimeoutStartSec=4min`, formerly 2
minutes). With at most one outstanding Pushover receipt for this failure,
the worst-case estimate for the page is about 3.5 minutes. Allow up to
15 seconds for `systemctl` to name the failed run and 10 seconds for the
record's lock. Under the lock, allow four journal reads of up to 15 seconds
each plus about 3 seconds of re-reads for the run's late line, 30 seconds
per channel for three channels in turn and 30 seconds for one Pushover
cancellation. The four reads cover the run's own line and systemd's line,
one last read of the run's line and, if it still has none, systemd's line
again. Before the reads, the hook tries pending cancellations and any
requested by the initial route. After the page it tries only cancellations
first requested by the route after the wait.

Normally, reminders are at least an hour apart and the reporter drops a
receipt once it is more than 35 minutes old (30 minutes for the emergency
plus a 5-minute margin). A restored record can contain several recent
receipts for one failure. The hook and the periodic reporter process each
eligible cancellation in turn while Pushover is available. Each request
can take up to 30 seconds, so several can exceed the estimate and the
hook's 4-minute timeout can cut delivery short. The estimate excludes
closing earlier incidents. The hook closes them after it sends and saves
the page. A later reporter firing can retry a close cut short by the
timeout. The longer timeout takes effect when the release installs the
unit file in the usual window (`provision.sh services`).

**When it rings your phone.** A session is near on weekdays 05:30–16:00 New
York time, on a day the NYSE trades (16:00 even on an early close). Then Pushover takes the page at once.
Outside those hours, with the shipped setting, Pushover is held back, and a unit
still failed when the next session is near pages then ([alerts and
dashboard](alerts-and-dashboard.md#paging-invariant)). While a maintenance
window is open, only an operational failure is recorded and held, and is paged
at the first firing after the window closes if the unit is still failed. A
failed engine, adapter or Gateway service while a session is near is never
held: it pages at once, and so does a held failure that becomes capital-safety
during the window, when a session becomes near ([alerts and
dashboard](alerts-and-dashboard.md#maintenance-windows)).

- One page per failure, not per failed run. Every start of a unit is a new
  run with its own invocation ID (`systemctl show -p InvocationID --value
  <unit>`), which systemd hands the hook, and the page is keyed by the run
  that began the failure. A failure lasts until the unit is seen well: a
  reporter firing finds the engine or the adapter not failed, or, for the
  reporter itself, a firing finishes without a fault. Every run that fails
  before that (a unit you restart that fails again, a reporter that fails on
  each 5-minute firing) is the same failure: it is not paged again and its
  page is not sent again. While it goes
  on, at most once an hour, a reminder `<host>: <unit> still failing` is sent
  (by a later failed run, or by a reporter firing that finds the unit still
  failed), saying since when and, once two or more runs have failed, how
  many, as a reminder of the same failure. A failure after the unit was seen well pages
  again. A late hook, or an older sample, naming a run of an engine or of the
  data job that a reporter firing already saw
  well is not a new failure: it pages nothing and leaves the
  incident closed, even if the save after the close was lost, since the run
  is marked handled in the save made before anything is closed. The reporter
  remembers the 16 runs of each unit it most recently marked handled; a late
  hook naming a run handled before those pages again as a new failure. The record is `unit-failures.json` in
  `/var/lib/trend-investing/reports/`.
- The data job is the exception to reminders and to the heartbeat. The same
  holds for the Flex readers, the memory sampler, the CPU steal check, the
  network watchdog and the port guard. The data job's timer
  runs it again at the next firing, so a failed data job is paged once by the
  hook and never reminded: a retry that fails again is the same failure, with
  no second page. If the hook could not deliver its page (a channel was down),
  the reporter's next firing sends it once; it never reminds. If the job has
  already ended well by then, the reporter instead pages `<host>: <unit>
  failed and recovered` once ([alerts and
  dashboard](alerts-and-dashboard.md#paging-invariant)). The reporter
  does not name the data job in a state-at-start page. The data job being
  failed never holds back the outside heartbeat (only the engine, the
  adapter or the Gateway being failed does), and a page the reporter cannot deliver for it
  is written to the journal and tried again at the next firing without failing
  the firing, so a data job failure never silences the heartbeat that would
  tell you the server itself went down. The page ends when the reporter's firing
  sees the data job inactive: after a later run ends well (a retry still
  running does not end it), and also after a reboot or `systemctl
  reset-failed ti-data`, which clear the failed state without any run. A run
  that fails after that pages again. Until then no further page comes, so
  after you fix the cause, `sudo systemctl start ti-data` and wait for it to
  finish: that run ending well is what closes the incident. Started on an
  evening it is a quiet wait that writes no stream (market data chapter,
  "The free plan's timing"): the next trading day's morning firing records
  the session, or you run `ti-data --session <date>` once Massive serves it.
- The Gateway port guard (`ti-gateway-guard.service`) pages once through the
  same hook. Every reporter samples it through `-resolve-units`: if the hook
  could not deliver, a firing retries the page. It never reminds or holds back
  the heartbeat. A firing that sees it `active (exited)` after a successful
  load resolves the incident; this is the normal state of its oneshot with
  `RemainAfterExit=yes`. Any other state keeps the incident open: `inactive`
  (stopped, or never loaded) is not evidence that the rules loaded, so,
  unlike a job, the guard is never resolved by being inactive. The same holds
  if the guard is listed under `-units` instead. While its incident is kept
  this way, each firing logs `reporter: ti-gateway-guard.service is <state>
  (<substate>) and not active (exited): its incident is kept open`. An
  incident already resolved, whose close one channel has yet to take, is not
  kept open: its close is retried at each firing whatever the guard's state,
  and no such line is logged for it. A guard
  failure held by a maintenance window is paged at the first firing after the
  window closes unless the guard is `active (exited)` by then; a guard stopped
  meanwhile does not silence it, and a channel that missed that page is sent
  it again at each later firing until it takes it. A held failure the guard
  recovered from (`active (exited)`) inside the window is over even if the
  guard is stopped afterwards: the firing after the window logs `held during
  maintenance and recovered: ti-gateway-guard.service (<window end>)`, pages
  nothing and keeps no incident open, and a later failure pages as its own. Fix the rules and load the guard as described under
  "The server's own guard on the Gateway's ports".
- The reason is the failed run's own last journal line. A run that wrote
  nothing (a start systemd refused, such as a missing `run.env`) is explained
  by systemd's own line about that run, such as "Failed to load environment
  files: No such file or directory"; it is never a line from an earlier run.
  A run that did execute can have its own line reach the journal a moment
  after systemd's "Failed with result" line. So unless systemd's lines show
  a start it refused (such as that missing-file line), the hook reads the
  run's own last line again, under the record's lock, until it has stayed
  the same for a second, for at most about 3 seconds plus one more read; a
  read that fails, or finds nothing after a line was seen, ends the wait
  with the last line seen; a read that fails with no line seen, and no line
  of systemd's either, makes the page say the journal could not be read. The page then gives the run's latest line, or
  systemd's line if the run has none (read again after the wait, else the
  one read before it). The hook waits only when it is about to send that
  run's page, and only after saving its sight of the failure, so a hook
  stopped during the wait leaves the failure for the next reporter firing
  to page; a later run of a failure already paged, a held failure or one
  with no working channel never waits. No firing can begin the failure
  episode during the wait, so Pushover's deadline still counts from the
  hook's first sight of the failure. The hook decides any explicit
  maintenance hold before the wait and routes the page again after it.
  If that route finds an active scheduled IBKR quiet window, the hook
  requests cancellation of the failure's operational Pushover emergencies.
  It tries to save the new requests before sending the page and attempts
  each once afterwards. If the save fails, the hook still sends the page
  with a warning and reports the error. If Pushover refuses, the reporter
  retries a saved request when it next processes the incident for delivery
  or recovery with Pushover available and the receipt still unexpired,
  even after the window has ended. The hook never retries a cancellation
  it already tried before the wait. It routes any reminder of that same
  run separately, reading the clock again after the page and any new
  cancellation attempts. The page counts as taken when the hook read
  the failure under the record's lock,
  before the wait, not when the wait ended, so a firing that saw the unit
  well during the wait ends the failure, and the next one pages afresh. Each
  channel's first reminder falls due after the applicable reminder interval
  from delivery, normally one hour, subject to routing. Each channel uses
  its own delivery time. When a reporter firing sends a page the hook missed,
  it reads the reason without this wait, using up to two journal commands
  of up to 15 seconds each (the run's own output,
  then systemd's lines for a run with none).
- The reporter's every firing asks systemd once, at its start, for the engine's
  and the adapter's state and run (`systemctl show`). The reporter treats the
  whole answer as unreadable if any nonblank line lacks `=`, has an empty
  key, has a key that is not a systemd property name (letters, digits and
  underscores, not starting with a digit), or repeats a key, and fails the
  check as it does for a `systemctl` that cannot be run. The Gateway
  restart check fails its sample on such an answer in the same way. The
  daily summary and the dashboard's data job card read the data job's
  answer the same way and then show its last run as unknown. A failed run that the hook
  did not page (the hook could not reach a channel, the unit failed before the
  hook was installed, or you started a unit that was already failed and
  systemd refused the start, which systemd does not hand to the hook) is paged
  at that firing (unless its failure was already paged), and the
  state-at-start page, while a session is near, names every failed trading unit, so a reporter
  restarted after the failure still tells you. For the engine, the adapter or
  the Gateway, an answer that is not evidence (an empty `ActiveState=`, or a
  state systemd does not define) fails the check instead, as a systemctl
  that cannot be run does: there is no unit-failure backup page, reminder or
  resolution at that firing, the data job's included, so every open page is
  kept untouched, the firing fails and no outside heartbeat ping is sent. The
  state-at-start page is separate: it can still name a failed unit whose
  answer was usable. For a unit that is only resolved (the data job, the Flex reader,
  the port guard), such an answer is logged and retried at the next firing,
  keeps its page, and holds back nothing. The log line names the unit and
  the step that failed: `page` covers the unit's page, `resolve` the resolve
  of a recovered one, and the close of an episode that has ended is logged as
  `page` when it happens with a page and as `resolve` otherwise (always so for
  the port guard's retry at each firing):
  `reporter: a resolve-only unit's (a job's or the Gateway port guard's)
  page or resolve could not be completed and is retried at the next firing:
  <unit>: page: ...`. The page of a unit that was not
  failed at the firing's start is resolved; a page sent, or a failed run of
  the same failure recorded, after the firing started is left for the next
  firing, so a unit that fails again while a firing runs keeps its failure record
  open.
- A failure of the reporter itself is paged by the hook too, once, however
  many firings fail after it (with the hourly reminder), and resolved by the
  next firing that finishes without a fault.
- If the hook itself fails (`systemctl status ti-unit-failed@<unit>.service`),
  no channel may have taken the page. systemd does not run that failed hook
  invocation again. The reporter's next firing pages the failure only if the
  unit is still failed when it asks systemd: an engine, adapter or Gateway
  (paged, then reminded) or a data job, Flex reader or other job that pages
  once (paged once). A job that ran again and ended well before that firing
  is paged at recovery instead, once, as "<unit> failed and recovered", if
  the hook recorded the failure before its page failed, even when no channel
  could be set up; a failure the hook never recorded is not paged. The same
  holds for the reporter's own failure and for the monitored trading units:
  the next firing that finds the unit well sends the owed recovery page, and
  otherwise the reporter is paged again only by the hook of a later firing
  that fails too. An issue alone never counts as delivering a recovery page:
  it stays owed until a phone channel takes it. Until then the firing fails,
  except for jobs checked only for recovery, whose delivery errors go to the
  journal; a failed save always fails the firing. The hook can also fail after delivering an
  unrecorded page, when the record's lock was not got or the record could not
  be read.

## What can go wrong, and what happens then

| What you see | What the program does | What you do |
| --- | --- | --- |
| The server has rebooted | The secrets are locked: every unit that needs one refuses to start; the dashboard starts; every engine and the adapter stay stopped | `sudo ti-unlock`; approve a phone prompt if one comes; start the Traditional IRA's Gateway (`sudo systemctl start ti-gateway@trad-ira`); start each engine as a fresh run you approve, run its warm-up, then start its adapter ([restart](restart.md)) |
| `sudo systemctl start <unit>` says "Assertion failed on job for <unit>", or its journal says "Starting requested but asserts failed"; or Healthchecks pages that the reporter's check is down soon after a boot | The secrets have not been unlocked since the boot. systemd refuses to start the Gateway, the engines, the adapter, the data job, the reporter, the Flex reader and the failed-unit page; the timers keep firing and are refused each time; nothing reaches IBKR | `sudo ti-unlock` ("Unlocking the secrets after a boot"); then start what you start by hand. If only a unit's view is missing (`/run/trend-investing/secrets/units/`) while the rest is unlocked, `sudo ti-secrets migrate` makes the views again without the passphrase |
| `ti-unlock` (or `ti-secrets`) says "the passphrase is wrong, or ... is damaged; nothing changed" | Nothing is unlocked or changed | Type it again from your password manager. If the right one is refused, the file is damaged: restore it from a snapshot taken after the move to encrypted files |
| `ti-unlock` (or `ti-secrets`) says "swap is on (...)" or "cannot read /proc/swaps" | Nothing is read, decrypted or changed | Turn swap off and keep it off ("Swap must stay off", in "Unlocking the secrets after a boot"), then run it again |
| `ti-secrets passphrase` says "an encrypted temporary file left by a command cut short is still there" | Nothing is changed | Remove the file it names (`sudo rm -r <file>`), then run it again |
| The passphrase is lost | The encrypted files can never be read; there is no recovery | Fill every secret in again: remove the `.gpg` files (`sudo rm /etc/trend-investing/*.gpg /etc/trend-investing/accounts/*.gpg`), run `sudo deploy/provision.sh services`, which asks for a new passphrase, then select the joint login again with `sudo ti-gateway-login joint`, and enter each secret with `sudo ti-secrets edit` |
| `provision.sh services` stops with "verification failed, nothing replaced and no plain text removed", or with "both exist and differ" | The plain-text file is kept and no encrypted copy replaces anything | For the first, run it again; if it keeps failing, see `journalctl` and the disk space. For the second, keep the right one as the message says, then run it again |
| The Sunday phone prompt is missed | IBC exits, the unit starts it again after 30 seconds, and a new prompt arrives each time; nothing reaches IBKR meanwhile | Approve the next prompt (`docs/runbooks/gateway-login.md`) |
| `ti-gateway` failed and stays down (the page `<host>: ti-gateway.service failed`); `journalctl -u ti-gateway` names the login file, reports a line number or says "login retries stopped" | Staging in `ExecStartPre` exits 64 before rendering if the login file is missing, empty or for the wrong trading mode, or if a line lacks `=` or has an unknown key. systemd retries after 30 seconds, up to three starts in ten minutes. The renderer in `ExecStart` exits 78 for a missing username or password, 64 for an invalid value such as a bad `TWS_READONLY_API` setting, or 65 if IBC's template lacks a required key. Exit 77: the program stopped the retries (3 login attempts within 24 hours without an accepted login, or a counter it could not trust, or IBC output it could not watch), so IBKR cannot lock the login. IBKR's nightly session reset around 00:10 ET (longer on Friday nights) can also refuse a password that just worked. From 23:40 to 01:00 ET the unit waits it out internally: the journal says "gateway-start: reset wait: login refused at HH:MM ET inside IBKR's nightly reset hour; waiting Nm until HH:MM ET (consumed reset allowances M of 4 in 24h)". There are at most 4 uncounted reset refusals in any rolling 24 hours, then the three counted refusals (at most seven in any rolling 24 hours without an accepted login). Restarting resumes the remaining wait; journal failures cannot skip it. At the fifth reset refusal or 01:00 ET, whichever comes first, counted retries resume; if the bound is then reached, exit 77 stops the unit and the next reporter firing pages the failed unit (the separate logged-out page can arrive earlier, as explained above). The unit does not restart on exit 64, 65, 77 or 78 from its start program, because none fixes itself. Its `OnFailure=` hook pages it at once, as for any failed unit, and the reporter holds back the outside heartbeat while it stays down | For the login file: check `sudo ti-gateway-login`, then fill in or correct the selected file (for `joint`, `sudo ti-secrets edit ibkr-login-joint.env`), then `sudo systemctl reset-failed ti-gateway` and `sudo systemctl start ti-gateway` (`docs/runbooks/gateway-login.md`). For exit 65, the installed IBC does not match the program: run `sudo deploy/provision.sh gateway` and tell the developer if it stays. After a nightly reset, recover by hand after 01:00 ET: `sudo systemctl start ti-gateway.service`, wait for "Login has completed" in the journal, then `sudo systemctl start ti-adapter-boost.service`. If the journal says "login retries stopped", check the selected login and clear the counter as below before starting. For "login retries stopped": check the selected login on IBKR's website, delete `/var/lib/ti-gateway/login-failures`, then `sudo systemctl start ti-gateway` ("The Gateway is logged out", above) |
| `<host>: IB Gateway is logged out` (or `journalctl -u ti-gateway` says "Unrecognized Username or Password" or "login retries stopped") | IBKR refused the login, typically after the nightly restart, and IBC left the dialog open. During the nightly reset window (23:40 to 01:00 ET), there are at most 4 uncounted reset refusals in any rolling 24 hours, of up to 15 minutes each, capped at 01:00 ET; restarts resume a persisted wait. After those, or outside the window, the start program stops IBC and systemd starts it again, at most 3 login attempts of any kind within 24 hours (two retries; IBKR locks at 10); then the unit stops with exit 77 and stays down. Class: operational. After the ten-minute detection grace outside restart windows, paging follows the escalation and shared schedule rules above. A current, uninterrupted reset-wait line from this night before 01:00 ET produces a quiet notice instead. Adapter 1100/2110 without restoration for at least three continuous hours uses this same incident, with the IBKR-unreachable title below when IBC shows a completed login and no later logout | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise check the selected login on IBKR's website, log out of any other session with the paper username; only if the Gateway's journal says login retries stopped, delete `/var/lib/ti-gateway/login-failures`; then run `sudo systemctl restart ti-gateway` (server, "The Gateway is logged out") |
| `<host>: IB Gateway is logged in but IBKR's servers are unreachable` | Class: operational. IBC's newest login event is a completed login; adapter 1100/2110 evidence meets the same three-hour rule, or, for an incident that stays open under the detection and recovery rules, an unrestored loss of any age selects it; once selected it stays until the incident closes or IBC shows a logout. The host Gateway incident key, detection grace, routing, reminders and resolution are unchanged | Do not restart the Gateway or start the adapters yourself. Read the healer journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`); inside a window wait for the healer; otherwise stop and tell the developer (give them the healer's row). The Traditional IRA's healer journal is `journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`. Inside a scheduled IBKR window the Gateway healer restarts the Gateway when the window ends if the adapter exits with the restart remedy, subject to its gates and restart limit. A stand-down row (`login-problem`, `order-busy`, `guard-unreadable`, `owner-stopped`) is diagnosis only. Check both journals for the affected account for recovery. Boost: `journalctl -u ti-gateway.service` and `journalctl -u ti-adapter-boost.service`. Traditional IRA: `journalctl -u ti-gateway@trad-ira.service` and `journalctl -u ti-adapter@trad-ira.service`. |
| `<host>: IB Gateway reset wait` | Class: operational. Among matching start/reset-state evidence, the newest state records a refused-login reset wait on this night between 23:40 and the first 01:00 ET, strictly newer than the newest completed-login timestamp. An interrupted wait does not count; unrelated gateway-start diagnostics do not change the state. ntfy and the alerts repository receive one scheduled IBKR interruption notice; Pushover receives none during the wait | Let the bounded reset wait finish. At 01:00 ET ordinary logout detection and paging resume |
| The IBKR password is wrong | Outside the nightly reset window (23:40 to 01:00 ET), the refused login is retried at most twice (3 attempts in all; any start counts, so after a good login fewer), then the unit stops, so IBKR cannot lock the login; you are paged | Check `sudo ti-gateway-login` and correct the selected file (for `joint`, `sudo ti-secrets edit ibkr-login-joint.env`), delete `/var/lib/ti-gateway/login-failures`, start it again (`docs/runbooks/gateway-login.md`) |
| The journal of `ti-data` or `ti-reporter@boost` says "waiting for the account's first run" (the unit is not failed) | No engine run has been started, so there is nothing to record or report. The data job writes nothing; the reporter sends no alert and, if nothing else is wrong, pings the heartbeat. Nothing is paged ("The reporter before the first run", above) | Start the Boost engine once (`docs/runbooks/durable-log.md`, "Restarting an engine") |
| A unit failed because its program is missing from `/opt/trend-investing/bin/` (`provision.sh services` printed "no .../dist/...: ... is not installed"; where one is installed it instead prints "no .../dist/...: the installed ... is kept unchanged", and that program is not the one missing) | Nothing of that program runs | Build it on the Mac (`deploy/build-engine.sh`, `deploy/build-data.sh`), copy `dist/` beside `deploy/`, run `sudo deploy/provision.sh services` again. Where `ti-release` manages the programs, install a release instead; only `ti-data` still comes from `dist/` |
| `ti-engine@<instance>`, `ti-adapter-boost` or `ti-adapter@<instance>` was skipped, not failed (`systemctl status` says its start condition was not met) | It did not start: the engine has no binary, `.env` or `.config` for that account; the adapter's `ibapi`, code or configuration is not installed | Install what is missing (`provision.sh twsapi`, `provision.sh adapter`, `provision.sh services`) before starting it |
| CPU steal stays high (you are paged: "ti-cpu-steal.service failed") | Steal was above 30% for 15 minutes, or the counters could not be read, or the saved readings were corrupt; `journalctl -u ti-cpu-steal` says which. When steal is high, everything on the server runs slowly, and the network service can give up | If the saved readings were corrupt, do nothing: the check recovers by itself. Otherwise look at the CPU credits (burst capacity) in the Lightsail console. Find what is busy with `top`, and stop it if it is not a trading unit. If the credits run out again, the server needs a bigger plan ("Moving the server to a bigger plan"). The page ends after 15 minutes at or below 30% |
| The network failed and was restarted (you are paged: "ti-network-watchdog.service failed") | The primary interface had failed or lost its address, and the watchdog restarted networking; `journalctl -u ti-network-watchdog` says for how long. If its last line says "still failed", the restart did not help; if the journal says "the restart command failed or did not confirm in time", `systemctl` refused or did not answer within a minute, so the restart may or may not have happened (`journalctl -u systemd-networkd` shows whether it did), and the page counts it as an attempt, not a confirmed restart. If it says "no reading has worked", nothing had failed that it could see: it cannot read the network, and is not watching it | Check that the Gateways and adapters reconnected (the dashboard), and look for high CPU steal at the same time (the row above). If it is "still failed", read `networkctl status` and `journalctl -u systemd-networkd`; a reboot is your decision ("After a reboot"). If it is "no reading has worked", the same line names the command that did not answer, or why its answer was no use |
| The memory sample fails (you are paged: "ti-memory.service failed") | Nothing complete is appended: a fault before the write adds no row, and a half-written last row is refused by the report, which names it; `journalctl -u ti-memory.service` says why | Check `memory.env`, memory accounting and the record directory permissions, then `sudo systemctl start ti-memory.service`. Its timer retries every five minutes; one page covers the episode, the reporter pages if the hook could not, and a good run resolves it. Keep any measurement gaps visible |
| The data job fails (you are paged: "ti-data.service failed") | The unit shows failed; `journalctl -u ti-data` says why (a 403 that is still there at 08:05 reads "Massive still refuses session ..."); no file is written for the session | Fix the cause and `sudo systemctl start ti-data` ([market data](market-data.md)); you are paged once, not reminded, and the incident ends when a run ends well, so wait for that run to finish ("A failed unit") |
| The end-to-end test (step 5 of "Your own ntfy server") shows nothing on the phone | The phone is not on the tailnet (Tailscale off, or not set to stay on), the app is subscribed on another server, or the server cannot reach ntfy.sh to wake an iPhone (`journalctl -u ti-ntfy` names the upstream) | Turn Tailscale on and set it to stay on (step 3); check the subscription's server URL is exactly `TI_NTFY_SERVER`; check the server reaches the internet (`curl -sI https://ntfy.sh`) |
| `ti-ntfy` fails, or the summary stops reaching your phone while Pushover pages still do; `journalctl -u ti-ntfy` names it | Your own ntfy server is down or has no Tailscale address yet. The unit tries again every 10 seconds; the reporter retries the summary at every firing and the run ends with an error naming `ntfy:`. Incident pages go to Pushover as well and are not held back | `sudo systemctl status ti-ntfy`; if Tailscale was signed out, `sudo tailscale up --ssh` and `sudo systemctl restart ti-ntfy`; if the configuration is missing, `sudo deploy/provision.sh ntfy` |
| `provision.sh ntfy` printed "SKIPPED the ntfy server's configuration: Tailscale is not signed in yet" | The program is installed; the server is not configured or started | `sudo tailscale up --ssh`, then `sudo deploy/provision.sh ntfy` again |
| `provision.sh ntfy` stopped with "is not a Tailscale address" | The address it was given is outside `100.64.0.0/10`; it configures nothing, so the server cannot be exposed | Do not set `TI_NTFY_ADDRESS` by hand on the server; sign in to Tailscale and run it again |
| The reporter fails every firing | Nothing reaches your phone; the error is in `journalctl -u ti-reporter@boost` | [alerts and dashboard](alerts-and-dashboard.md), "What can go wrong" |
| A page from Healthchecks (through Pushover) that your check `trend-investing-reporter` is down | Healthchecks received no ping for 20 minutes (period 5 minutes plus 15 minutes' grace): the server is down, the timer stopped, the firings fail, a trading unit is failed, every firing withheld the ping for its clock evidence, or every firing withheld the ping for the unit record, or a window was replaced, extended or followed by another while a trading unit was failed ("How to tell it from an engine alert", above). Nothing on the server sent this page; it works even when the server is dead | Check the server is up and reachable over Tailscale (the dashboard, or `ssh`). If it is: `systemctl list-timers ti-reporter@boost.timer`, then `journalctl -u ti-reporter@boost -n 50` for the run's error or a `heartbeat withheld` line; for the latter read its reason in [alerts and dashboard](alerts-and-dashboard.md), "The clock at the ping", "The unit record at the ping" or "The outside heartbeat", and "The clock" above. If the server is dead, start it from the Lightsail console, then read "After a reboot" |
| The reporter's journal says "the heartbeat ping was not sent: ..." | The reporter's run is unaffected; it will ping again at the next firing. The reason is the kind of failure only (an address that is not an absolute URL, the service not reached or not answering in time, or the status it answered), never the address | If the pages from Healthchecks come anyway, check `TI_HEARTBEAT_URL` in `secrets.env` is the check's full ping address and that the server can reach the internet. A single line during a Healthchecks outage needs nothing |
| No page from Healthchecks when you stop the timer (the test above) | The check is not wired: the address is missing or wrong, the period or grace is wrong, or the Pushover integration is not ticked on the check | Healthchecks' page for the check shows the last ping; fix the address, the 5-minute period, the 15-minute grace, or the integration |
| A page from the server, titled with the unit's name and ending "failed", that a trading unit failed | The engine, the adapter or the reporter stopped; only the adapter's exit-3 Gateway remedy may trigger the bounded healer. Otherwise systemd does not restart them; or the data job failed, which its timer runs again at the next firing; or the Gateway port guard (`ti-gateway-guard.service`) failed to load. See "A failed unit" above | Read the manual row the page names, then `journalctl -u <unit>`. To veto adapter healing, `sudo systemctl reset-failed <adapter>` (row `owner-stopped`); stopping an already failed adapter alone is not a veto |
| `provision.sh firewall` printed "SKIPPED firewall: Tailscale is not signed in yet" | The firewall is not changed, so the public door is still open | `sudo tailscale up --ssh`, then `sudo deploy/provision.sh firewall` again |
| The disk fills | An engine that cannot write its log stops deciding and releases nothing more (ADR 0027); the data job writes nothing; the reporter cannot save its state | Free space, then resume or start as `docs/runbooks/durable-log.md` says |
| The server's clock drifts behind IBKR's | The engine counts the account reading as stale and blocks every sell (`stale-broker-snapshot`); the sale back to 98% is withheld and you are alerted to that. The reporter's own clock check pages you first, within 10 minutes of the drift ("The server's clock failed its check") | Run the clock check ("The clock", above); fix the time syncing (or, on the Mac mini, the Mac's automatic date and time), then wait for the next close |
| `provision.sh gateway` stops with "refusing the Gateway tree: ... is a symbolic link" | The Gateway tree under `/var/lib/ti-gateway/Jts` belongs to the `ti-gateway` service user, so root follows no link in it: a linked `Jts`, `Jts/ibgateway`, Gateway folder (`Jts/ibgateway/<major>`) or install marker (`.installed-<sha256>` in that folder) stops the step before anything is installed, created or changed through it. The check runs before the installer download and again after it, since a download can take a long time. `Jts` and the install marker are created by `ti-gateway`, never by root; the marker is created only where nothing exists at that path yet; a rerun that finds a genuine marker installs nothing | Something put a link there that the program never makes. Look at it first (`sudo ls -la` on the path named, and `sudo readlink` on it) and note what it points at, in case something on the server was tampered with. Then remove the link alone (`sudo rm <path>`, with no `-r`, which removes the link and not what it points at) and run `sudo deploy/provision.sh gateway` again; it reinstalls the Gateway if the marker was the link |
| `provision.sh services` is run again after paper edits | Your edits stay: every engine `.env` (with its `TI_MODE`) and `.config` already on the server is kept, with the shipped one beside it as `.env.example` or `.config.example`, and so is each adapter's `.json` | Compare each `.example` with yours and copy by hand any line it adds |
| A disk is lost | Only Lightsail's automatic snapshot can restore it: daily, so up to a day old ("Backups") | `docs/runbooks/durable-log.md`, "A log that cannot be read" |

## What is pinned

Every download is fixed in `deploy/versions.env` by version and SHA-256, and provisioning stops on a mismatch.

Each download `provision.sh` makes (the Gateway installer, IBC, the TWS API, protobuf, Tailscale and ntfy) has a 20-second connect timeout, an hour per attempt and a 2 GiB cap, as `ti-release`'s downloads have their own limits (five minutes per attempt, ten minutes in all). An attempt that moves under 1 KiB a second for a minute counts as stalled and ends then, and no retry starts after the first hour, so the worst case is about two hours for one download (a stalled one ends in a few minutes) before "could not download ..." is printed instead of hanging `provision.sh gateway`. In both, a download that leaves no regular file at the output is refused like any other failed download (some curl builds exit 0 after a failed read and write nothing), while an empty (zero-byte) regular file reaches the caller's checks (checksum, attestation or parse), which refuse it; and a regular file left at the same path by an earlier download is removed first so it cannot stand in for it. A symlink, or anything else that is not a regular file, already at the output path is refused before downloading, and nothing there is removed.

The one exception is the container rehearsal (`deploy/rehearse.sh`): IBKR replaces the Gateway's and the TWS API's installers at their links, so the rehearsal checks the files served today against the checksum it computes, through `TI_REHEARSAL_INSTALLER_SHA256_GATEWAY` and `TI_REHEARSAL_INSTALLER_SHA256_TWSAPI`, and logs both the pin and the value it used. A TWS API file that installs another `ibapi` version than the pin fails the rehearsal, naming both versions; one that reports the pinned version is logged as not the pinned file, since the install record then names the pinned version with the rehearsal's checksum. On the server either setting stops `provision.sh` with a message; the pins here never change that way (`docs/runbooks/lightsail-deployment.md`, "Bumping a pinned version").

| Pin | What it is | Installed by |
|---|---|---|
| IBC 3.24.2 | The Gateway's login controller | `provision.sh gateway` |
| IB Gateway 10.50.1f | IBKR's Gateway | `provision.sh gateway` |
| TWS API 10.51.01 | IBKR's Python client, `ibapi` | `provision.sh twsapi`, into the adapter's own environment |
| protobuf 5.29.5 | The Python package `ibapi` needs (PyPI's pure-Python wheel, one file for both machine types). **Proposed to the owner 2026-10-20 as a new runtime dependency (`docs/dependency-policy.md`); not final until ratified.** | `provision.sh twsapi`, before `ibapi`, offline |
| Tailscale 1.104.1 | The private network | `provision.sh base` |
| ntfy 2.29.0 | Your own push server for the daily summary (Linux amd64 release, checked against the SHA-256 in the release's `checksums.txt`) | `provision.sh ntfy` |

## What backs this

- Plan sections 3 (architecture), 7 (operations) and 8 (costs); ADR 0025,
  point 6 (IB Gateway under IBC, credentials only on the server); ADR 0026,
  point 8 (one engine and one client ID per account); ADR 0027 (the restart
  model: systemd never restarts an engine).
- `deploy/provision.sh`, `deploy/systemd/`, `deploy/etc/` and
  `deploy/versions.env` (every download pinned by its SHA-256).
- `deploy/rehearse.sh` checks the provisioning in a clean Ubuntu container
  (it runs twice and the second pass changes nothing; secrets are root-only;
  every unit passes `systemd-analyze verify`; the engines' client IDs are
  distinct). What was and was not rehearsed is listed in
  `docs/runbooks/lightsail-deployment.md`.
- `TestTheServiceFileStartsTheEngineWithExplicitSettings` (`cmd/engine`)
  pins the engine unit's settings; `TestTheServiceFileRunsTheReporterOnTheEnginesLog`,
  `TestTheTimerMakesTheRepeatAndAcknowledgementBoundsTrue`,
  `TestTheProvisionerInstallsAndEnablesTheReporter` and
  `TestTheProvisionerStartsWhatItEnablesAndStopsWhatItRemoves` (`cmd/reporter`)
  and `TestTheServiceFileServesTheBoostLogOnTheOnePort` (`cmd/dashboard`) pin
  the reporter's and the dashboard's units, timer and installation; `adapter/marketdata/tests/test_tidata.py`
  checks every firing of the data job's timer against the settle time.
