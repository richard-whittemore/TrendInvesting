# Runbook: the first real paper order

*For the owner. A step-by-step checklist for the first order the program
ever sends to IBKR's paper servers: who does what, in what order, what to
look at afterwards, and what to do if it stops.*

The sending path has so far been tested only against a stand-in for IB
Gateway (a "fake gateway" that answers like IBKR, with invented accounts and
prices); the whole paper day is rehearsed against it with the real engine
deciding Boost (B3). This checklist is the hand-run paper-account test that ADR 0025
(Consequences) calls for, and the start of the plan's Phase 4 (IBKR paper
trading, `docs/live-trading/plan.md` section 9). Nothing here touches a live
account or real money, and AGENTS.md rule 5 still holds: the program sends
nothing live.

## What waits for what

Every piece the first paper order needs is now built. Each step below is
still tagged as it was written:

- **[NOW]** Could be done on what was first on `main`: the paper sender,
  the `twsapi` step of `provision.sh` and the manual chapter
  `docs/manual/paper-trading.md`.
- **[AFTER SECOND HALF]** Waited for the second half of the paper-sending
  work: the real IBKR client, installing IBKR's `ibapi` into the adapter's
  environment and the adapter's main loop, and then for the paper day's
  inputs: the data job's file, its delivery, and the account and broker
  snapshots and the mark made from one reading after each close. All of it
  is built; these steps can be done now, after the dry-run month (D14).

Do the owner steps in part A that are **[NOW]** first: they take the longest
(IBKR's login and phone approval) and block nothing else.

## Safety rules that apply to every step

- **The engine and adapter never handle your IBKR login** (ADR 0025, point 6).
  On the Mac mini, enter it in IB Gateway's login screen. On the server,
  run `sudo ti-secrets edit ibkr-login-joint.env` and enter the paper
  credentials only in the editor (A3, ADR 0028). Never paste them into an
  issue, a pull request, a chat with an agent, a shell command line or a
  screenshot.
- **This repository is public.** Your paper account number (it begins `DU`;
  this document calls it "your paper account (DU…)") is written only on the
  machine that runs the test, never in a file under version control, a
  ticket, a pull request or a chat. It is not a password, but together with
  other details it identifies you, and the rule is simpler than judging each
  case.
- **Paper only.** Today the engine refuses a paper configuration that names
  an account not beginning `DU`, and refuses a start mode that differs from
  its configuration's mode. **[NOW]** The adapter's configuration refuses the
  same mismatch, and the sender sends only to a paper account that your IBKR
  login manages (the manual's "What sends" in
  `docs/manual/paper-trading.md`). A live-mode configuration is a different
  thing and is not what this checklist builds: nothing here sets live mode.
- **Do not trade by hand in the paper account during the test.** A hand trade
  at IBKR looks to the program like a fill it did not make, and the morning
  reconciliation will say so.

## A. Steps only you can do

### A1. Choose the machine for the first test [NOW]

The plan puts the engines and IB Gateway on the Lightsail server
(`docs/live-trading/plan.md` section 8; ADR 0025 point 6; the server is set
up by `docs/runbooks/lightsail-deployment.md`). The Mac mini is the
alternative for a first look. The trade-offs:

| | Lightsail server (the plan) | Mac mini (first look) |
| --- | --- | --- |
| Matches what will run live | Yes: the same machine, users, service units and the Gateway and TWS API builds pinned in `deploy/versions.env` | No: IB Gateway for macOS and the TWS API for Mac are different downloads from the Linux builds the pins cover |
| Checksummed download | `provision.sh gateway` fetches the pinned Linux file and refuses a mismatch; `provision.sh twsapi` does the same for the TWS API | You download the Mac installers yourself and compare their SHA-256 to a value you compute and write down; nothing in the repository pins them |
| Counts as the ADR 0025 point 5 coverage test | Yes, if it ran on the pinned Gateway (10.50.1f) and the pinned API (10.51.01) | No: it proves the order path, not that IBKR's execution history covers the nightly restart on the pinned versions. That test must be repeated on the server |
| Cost and effort | Needs the instance (a purchase only you make) and the setup in the Lightsail runbook, including Tailscale | Nothing to buy; no firewall or Tailscale to set up |
| Weekly phone approval (2FA) | The Gateway logs out each Sunday and sends a prompt to your phone | Same prompt, and the Mac must not sleep: a sleeping Mac drops the link mid-session |
| Credentials | Encrypted on disk. Only the Gateway gets the login, in memory (`deploy/libexec/render-ibc-config.sh`) | Typed into Gateway's login screen each time; keep it off the iCloud-synced Desktop |
| Where the account number goes | `/etc/trend-investing/`, root-owned | A local file outside the repository checkout and outside any synced folder |

**Recommendation:** use the server if it exists by the time the second half
is ready, because only a server run can count as the coverage test and the
pins make it checksummed end to end. Use the Mac mini only to get an early
look at the Gateway and the paper account, and say so in the record of the
test. The rest of this checklist is written for the server; where the Mac
mini differs, a line says so. The program's engine and adapter are the same
on both.

### A2. Install IB Gateway from the pinned, checksummed download [NOW on the server; Mac: your own download]

**Server.** Nothing to download by hand. After the Lightsail runbook's setup
steps 1 to 6 (instance, Tailscale, firewall), on the server:

```sh
cd TrendInvesting
sudo deploy/provision.sh gateway    # IBC and IB Gateway, checksum-verified
```

The script downloads IBKR's Linux installer, compares its SHA-256 with the
one in `deploy/versions.env`, and stops with "checksum mismatch" if they
differ. A stop is the safe outcome. IBKR replaces its "stable" installer
without notice and publishes no checksum, so a mismatch usually means a new
Gateway build, not tampering; do not edit the checksum to make it pass. Follow
"Bumping a pinned version" in the Lightsail runbook, which requires repeating
this test on the new build.

**Mac mini.** Download IB Gateway (stable, macOS) from IBKR's own download
page, compute `shasum -a 256` of the file, write the value and the version
somewhere private, then run the installer. Do not run an installer you cannot
trace to IBKR's page.

### A3. Log in with the paper credentials [NOW]

Your IBKR paper account has its own username and password, separate from your
live ones (IBKR sends them when the paper account is opened; they are shown
in Account Management).

For this test use Boost's joint paper login and account file. The
Traditional IRA has its own. On the server, `ti-secrets` edits a temporary
copy in memory and saves it encrypted on disk with the suffix `.gpg`
(`deploy/secrets.sh`, ADR 0028).

| Setting | File name for `ti-secrets` | Units that use it | Edit on the server |
| --- | --- | --- | --- |
| Boost's joint paper login and API settings | `ibkr-login-joint.env` | `ti-gateway` | `sudo ti-secrets edit ibkr-login-joint.env` |
| Boost account number (`IBKR_ACCOUNT_BOOST`) | `accounts/boost.env` | `ti-adapter-boost` and `ti-flex@boost` | `sudo ti-secrets edit accounts/boost.env` |
| Massive key (A6) and Boost Flex token and query IDs (B4) | `secrets.env` | `ti-data` and `ti-data@trad-ira` get the key. `ti-flex@boost` reads the Flex settings. | `sudo ti-secrets edit secrets.env` |
| Traditional IRA paper login and API settings | `ibkr-login-trad-ira.env` | `ti-gateway@trad-ira` | `sudo ti-secrets edit ibkr-login-trad-ira.env` |
| Traditional IRA account number (`IBKR_ACCOUNT_TRAD_IRA`) and its own Flex token and query IDs | `accounts/trad-ira.env` | `ti-adapter@trad-ira` reads the number. `ti-flex@trad-ira` reads both the number and the Flex settings. | `sudo ti-secrets edit accounts/trad-ira.env` |

Each adapter and Flex reader gets its own `accounts/<instance>.env`.
Leave any `IBKR_ACCOUNT_*` lines in `secrets.env` empty
(`deploy/systemd/ti-adapter-boost.service`, `deploy/systemd/ti-adapter@.service`,
`deploy/systemd/ti-flex@.service`, `adapter/ibkr/flex.py`).

- **Server.** `sudo ti-gateway-login joint` selects Boost's joint paper login.
  Run `sudo ti-secrets edit ibkr-login-joint.env`. Fill in
  `TWS_USERID` and `TWS_PASSWORD` with the **paper** username and password.
  Leave `TWS_TRADING_MODE=paper`. Save. Start the Gateway:
  `sudo systemctl start ti-gateway`, and approve the IBKR Mobile prompt on
  your phone within three minutes. `journalctl -u ti-gateway -n 50` should
  show a login and no credential. If it will not log in, see
  `docs/runbooks/gateway-login.md`, or the "Reconnect drill" in the Lightsail
  runbook.
- **Mac mini.** Open IB Gateway, choose "IB API" and **Paper Trading**, and
  type the paper credentials into its login screen.

The program never sees these. The adapter's configuration refuses any key
containing "password", "secret" or "token".

### A4. Enable the API socket for paper [NOW]

IB Gateway only lets a program connect if you say so. In Gateway's
Configure > Settings > API > Settings (on the server there is no screen:
`render-ibc-config.sh` sets the trading mode, the read-only flag and the refusal of non-local clients, so
the rest are Gateway's own settings and the listening check below is how you
know they are right):

| Setting | Value | Why |
| --- | --- | --- |
| Socket port | **4002** | IB Gateway's paper-trading port (4001 is the live one; the adapter's paper configuration must use 4002) |
| Enable ActiveX and Socket Clients | on | Without it the adapter's connection is refused |
| Read-Only API | **on (leave it on) for now** | A read-only API refuses every order, which is what you want until the moment of the first order. On the server this is `TWS_READONLY_API=yes` in `ibkr-login-joint.env`, the shipped value. You turn it off in B4, immediately before the first order, and leave it off while paper runs (owner decision of 2026-11-24; C) |
| Trusted IPs | `127.0.0.1` only on the Mac; on the server IBC renders an empty list, checked below | The adapter runs on the same machine as the Gateway. Do not add another address, and do not open the port in any firewall (on the server, see "Listening and reachability" below) |
| Allow connections from localhost only | on for the Mac | On the server the Gateway listens on every interface; check the nftables guard below and IBC's reject setting |
| Master API client ID | **11** (Boost's client ID) | IBKR shows an API client the executions of other clients, of TWS and of IBKR's own app only when its client ID is the Master API client ID. The adapter asks for every client's executions to check that nothing executed since the close (`docs/manual/paper-trading.md`, "A paper day"); with this set, its list has them all. On the server, set it once in Gateway's own settings as for the others (IBC does not set it); the adapter's check of the holdings and cash since the previous close does not depend on it |

**Listening and reachability.** A listening address says where the Gateway
accepts connections, not who can reach it. On the server the Gateway listens
on every interface. The server's own guard, the nftables table
`inet ti_gateway_guard`, is what keeps other machines out: it drops TCP
traffic to ports 4001–4004 unless it arrives on loopback (`lo`). Those ports
are 4001 (live), 4002 (the joint paper login), 4003 (the Traditional IRA's)
and 4004 (reserved for the Roth's). The IBC `reject` setting refuses clients
from other addresses. ufw also denies the four ports, but only as a second
layer: Tailscale's own rules can accept tailnet traffic before ufw sees it.

Check that the Gateway is listening and filtered (steps 1 and 2, on the
server) and unreachable from another machine (step 3, from the Mac):

1. **Listener.** `ss -ltnp | grep 4002`. A `0.0.0.0` or `*` address is
   expected. Do not try to change it. The Gateway does not listen before it
   has logged in.
2. **Firewall.** `sudo nft list table inet ti_gateway_guard` shows the input
   hook at priority -10 and `tcp dport 4001-4004 iifname != "lo" drop`.
   `systemctl status ti-gateway-guard --no-pager` shows `active (exited)`.
3. **Remote access.** From the Mac, `nc -vz -G 5 trend-investing-1 4002` must
   time out while the Gateway is listening. The Tailscale rules that close
   these ports come later, in B4 step 2; once they are in, this probe is also
   blocked by the Tailscale policy, so the `nft` listing is what shows the
   server's own guard.

Also follow the owner checks in
[the server's own guard on the Gateway's ports](../manual/server.md#the-servers-own-guard-on-the-gateways-ports),
including confirming that the adapters still connect.

**Mac mini.** On the Mac run `lsof -nP -iTCP:4002 -sTCP:LISTEN`; you should see
the Gateway's Java process listening on `127.0.0.1:4002` or `localhost:4002`.
If nothing is listening, the Gateway is not logged in yet or its API is off:
check the login (A3), then Gateway's API settings above (Enable ActiveX and
Socket Clients, port 4002), and run the check again. On the Mac, if the address is
`0.0.0.0` or `*` (every interface), "Allow connections from localhost only"
is off: turn it on and check again before going on.
Then check, as the owner: the Gateway log shows `Login has completed`, and `sudo grep -E '^(AcceptIncomingConnectionAction|TrustedTwsApiClientIPs)=' /run/ti-gateway/config.ini` (run on the server, not the Mac: it is the Linux IBC runtime file) prints `AcceptIncomingConnectionAction=reject` and `TrustedTwsApiClientIPs=` (an empty list). The guards are: the IBC files' modes; those two settings; the server's `inet ti_gateway_guard` nftables table, which drops non-loopback TCP connections to ports 4001–4004 independently of Tailscale and IBC; the Gateway's read-only API, which holds in dry-run only; and ufw's denies, a second layer that Tailscale's own input rules may bypass. Before turning read-only off, also add the Tailscale access rules that close ports 4001–4004 to tailnet devices, a separate owner step.
The
firewall's deny of those ports is only a second layer, since Tailscale's own
rules accept tailnet traffic first; IBC's `BindAddress` is the command
server's address and is not used.
Also confirm the paper account was given trading permissions for US stocks
and ETFs in Account Management (SPY is one); a missing permission shows up
later as an IBKR refusal (part D).

### A5. Put the paper account number on the machine, and nowhere else [NOW]

Find your paper account number (DU…) at the top of IB Gateway's window, or in
Account Management with the paper switch on. Then enter it on the machine,
by hand, in the places below. It is never committed, and the repository's
files never contain it, because the repository is public.

| Where | What | Why |
| --- | --- | --- |
| Run `sudo ti-secrets edit accounts/boost.env` and fill in `IBKR_ACCOUNT_BOOST=` | your paper account number, with no quotes and no spaces | The Boost adapter and Flex reader both read this number (A3). The engine reads its own configuration below. |
| The Boost engine's paper configuration, `/etc/trend-investing/engines/boost.config`: a copy of the shipped dry-run file with `"mode": "paper"`, `"account_id"` set to your paper account (DU…); the shipped `"warm_up_start": "2025-01-02"` stays | the mode and the account | The engine refuses to start if the mode in this file is not the mode you start it with, or if a paper configuration names an account not beginning `DU`. The file is hashed into the run (ADR 0016), so a change is a new run. `warm_up_start` must lie within Massive's two-year window, or the data job's warm-up cannot fetch the history, unless that history is already recorded: the shipped dry-run file already says 2025-01-02, inside it. 2025-01-02 is the recommended value (your choice: any session inside the window with at least 200 sessions before the first paper day); it stays inside the window until 2 January 2027, and should still work after that while the recordings are kept and no closure you recorded yourself is over two years old. Keeping the shipped value changes the paper configuration's hash only through the mode and account; choosing another date also changes it (`docs/manual/market-data.md`, "The one-time warm-up") |
| `/etc/trend-investing/engines/boost.env`: set `TI_MODE=paper` | the engine's start mode | It must equal the mode in the configuration |
| The adapter's configuration, `/etc/trend-investing/adapters/boost.json`: `"mode": "paper"`, `"paper_sending_enabled": true`, `host` 127.0.0.1, `port` 4002, the engine's `client_id` (Boost is 11), the timing values and `con_ids` with SPY's IBKR contract number. No `account_id`: the account comes from `accounts/boost.env` only, and naming it in both places is refused | the adapter's side of the binding | See B2 |

Two cautions:

- `sudo deploy/provision.sh services` never replaces a `*.env` or a
  `*.config` that is already there: the `TI_MODE` you set in `boost.env`
  and your edited `boost.config` are kept byte for byte, and the shipped
  ones are put beside them as `boost.env.example` and
  `boost.config.example`. A line a later shipped `.env` adds is yours to
  copy by hand.
- Check that `git status` in the checkout shows nothing new under `deploy/`
  before every commit or pull. The edits above are made in `/etc`, not in the
  checkout.

On the Mac mini, the same values go in files in a directory outside the
repository checkout (not on the iCloud-synced Desktop), and the engine and
adapter are pointed at them.

### A6. Put the Massive key on the machine [NOW]

The daily data job fetches SPY's prices from Massive with your own key. On
the server, `sudo ti-secrets edit secrets.env` and fill in the line
`MASSIVE_API_KEY=` (add the line if the file predates it). Like the account
number, it is never committed, pasted into an issue or typed on a command
line.

## B. Steps the program and the adapter take

Most of these are commands you start, but nothing in this part needs a
decision from you.

### B1. Fetch IBKR's TWS API [NOW]

```sh
sudo deploy/provision.sh twsapi
```

This downloads IBKR's TWS API 10.51.01 installer, verifies its SHA-256
against `deploy/versions.env`, and stops on a mismatch (ADR 0025 point 4,
amended). It is its own step and is not part of `all`, so a change at IBKR
never blocks the Gateway or the services. The file is not stored in the
repository (IBKR's licence terms) and the step only fetches and verifies it.

**Installing `ibapi` into the adapter's environment [NOW]**: the same
`provision.sh twsapi` step installs the verified build's Python client into
the adapter's own environment and records it; then install the adapter's
code and pin file with `sudo deploy/provision.sh adapter` from the same
checkout ([paper trading](../manual/paper-trading.md), "Starting the
adapter").

### B2. The configuration binds paper mode to the DU account [NOW]

Three checks, and any one stops the order (the manual's "What sends"):

1. the engine refuses a paper configuration whose account does not begin
   `DU`, or a start mode that differs from the configuration's mode;
2. the adapter's configuration refuses the same mismatch;
3. before every order, the sender checks the order is for that account, the
   connection came from that paper configuration, and IBKR's `managedAccounts`
   list (sent at the start of each session) includes the account. If your
   login does not manage it, the link is never treated as matched to IBKR and
   nothing is sent.

### B3. Rehearse against the fake with the real account-ID shape [NOW]

Before pointing anything at IBKR, prove the checks accept your account number
and the adapter's suite is green on this machine, then rehearse the paper
days with the real engine. None of it sends anything to IBKR. In a checkout
(the account number is typed at a hidden prompt, so it is not saved in shell
history or the screen):

```sh
make adapter-test
printf 'paper account (DU...): '; read -r -s ACC; echo; export ACC
python3 - <<'PY'
import os, sys
sys.path.insert(0, "adapter/ibkr")
from config import is_paper_account
print("shaped like a paper account:", is_paper_account(os.environ["ACC"]))
PY
unset ACC
```

The suite includes `adapter/ibkr/tests/test_paper.py`, which sends one SPY
order to the fake gateway and journals its answers. The second command prints
`True` only for an ID beginning `DU`. Do not paste the number into the
command line or into a file in the checkout. This check, and the
rehearsal's below, look only at the number's shape (it begins `DU`), so a
typo that keeps that shape passes both (the rehearsal's fake gateway is
told to manage whatever account you type). Only the real Gateway's
`managedAccounts` list proves that your login manages the account: the
link is never reconciled for an account the login does not manage, so on
the dry-run days a wrong number already keeps the adapter from reconciling
(you see either that the account could not be read or D5's message), and
the sender checks the list again before every order (check 3 above).

Then run the rehearsal of the paper days, which builds the real engine and
runs it in paper mode, deciding Boost, against the fake gateway (it asks
for the account at a hidden prompt too; if you press Return without typing
one, it runs with its synthetic account `DU0000001` instead and does not
say so, so type the number):

```sh
deploy/rehearse-paper.sh --account
```

It must end "rehearsal passed: nothing was sent to IBKR", with a `PASS`
line for each step ([paper trading](../manual/paper-trading.md), "The
rehearsal"): the warm-up, the day's reading as of the close, the engine's
decision and its one order sent once, the reconnect and restart reconciled,
and two fills after the close that cause the engine to withhold the day.
The rehearsal checks each fill's execution ID, time, quantity, price and commission against
the fake gateway's callbacks, and that its account, instrument and side are
the released order's own. After a crash resume it checks the cash
difference independently, then finds a holding no order explains at the
next start.

### B4. Start the engine and the adapter in paper mode [AFTER SECOND HALF]

On the server, paste one block at a time in the same Bash login. If any
step of B4 fails or prints something unexpected, stop here. Don't start
anything. Keep every file and bring it to a person. The example switches on Tuesday morning,
2026-10-27, after a dry run named `run-2026-10-25b`. Replace the example
names and dates with your own. A line beginning `~` is a pattern.
`deploy/rehearse.sh` runs steps 4–12 against the fake Gateway. Steps 1–3
and checking the actual account are yours. The rehearsal supplies a
synthetic executions proof in place of the owner's Flex setup.

**Prepare Flex before the switch.** Keep the dry run's Flex reader
enabled. If it is not set up, create the Activity cash query, Trade
Confirmation query and token ([reconciliation](../manual/reconciliation.md),
"What you set up once", steps 1, 2 and 4). Use `sudo ti-secrets edit secrets.env`
to fill in `TI_IBKR_FLEX_TOKEN=`, `TI_IBKR_FLEX_QUERY_ID=` (cash) and
`TI_IBKR_FLEX_TRADES_QUERY_ID=` (Trade Confirmation).

The reader needs an engine log. With a dry run, get today's proof before
step 4. For a never-run account do this after step 7. Enable the weekday
timer with `sudo systemctl enable --now ti-flex@boost.timer`. On a weekend
or holiday, or if today's reading is missing, run
`sudo systemctl start ti-flex@boost` yourself. Check
`sudo journalctl -u ti-flex@boost -n 20` and
`sudo cat /var/lib/trend-investing/flex/boost/executions.json`.
Require `state` of `read` and coverage from the last settled session
through the midnight that began **today in New York**. Friday morning's
proof cannot cover Saturday's midnight. Step 10 checks this again.

1. The Gateway is running and logged in (A3).
2. **Close the Gateway's ports to your other tailnet devices.** Read-only holds only in dry-run. Once paper sending is on, the IBC `reject` setting is the only guard inside the Gateway, so add the Tailscale access rules that close ports 4001–4004 to tailnet devices now, before the next step turns the Read-Only API off. The steps, the policy to paste and the checks are in `docs/manual/server.md`, "Closing the Gateway's ports to your other devices"; do not go on to step 3 until its checks pass.
3. **Turn the Read-Only API off, now, and not before.** On the server:
   `sudo ti-secrets edit ibkr-login-joint.env`, set
   `TWS_READONLY_API=no`, then `sudo systemctl restart ti-gateway` and
   approve the phone prompt if it comes; wait until the check in A4 shows
   port 4002 listening again. On the Mac: untick Read-Only API in
   Gateway's API settings. From here on the Gateway accepts orders
   from the adapter; it stays off while paper runs (C).
4. **Stop the dry run.** The paper run is a fresh run after the dry run's,
   never a resume, so do steps 4 to 11 in one sitting, from about 08:15 New
   York (step 8 says why), once the dry run's adapter has delivered that
   morning's file, if there is one (`docs/runbooks/durable-log.md`, "Start
   a fresh run after an earlier one", step 1). Stop the adapter, then the engine, then the data
   job's and the reporter's timers, so nothing fires for a run that is not
   started yet:

   <!-- rehearsed: paper-stop -->
   ```sh
   latest=$(
     set -euo pipefail
     dir=/var/lib/trend-investing/engines/boost
     sudo systemctl stop ti-adapter-boost >&2
     sudo systemctl stop ti-engine@boost >&2
     sudo systemctl stop ti-data.timer ti-reporter@boost.timer >&2
     sudo ls -1A "$dir/" >&2
     logs=$(sudo find "$dir" -maxdepth 1 -name '*.log' -print -quit)
     if test -z "$logs"; then
       evidence=$(sudo find "$dir" -maxdepth 1 \( -name run.env -o -name engine.lock -o -name '*.journal' \
         -o -name '*.json' -o -name quarantine \) -print -quit)
       if test -n "$evidence"; then
         echo "STOP: the folder has run evidence but no log ($evidence). Keep every file and bring it to a person." >&2
         exit 1
       fi
       echo "No earlier log. Confirm this account has never run before using -first-run." >&2
     else
       run=$(sudo sed -n 's/^TI_RUN=//p' "$dir/run.env")
       sudo test -s "$dir/${run:?missing TI_RUN}.log" || { echo "STOP: check TI_RUN against the logs" >&2; exit 1; }
       sudo -u ti-trader python3 -I - "$dir/$run.log" <<'PY' >&2
   import json
   import math
   import sys
   sys.path.insert(0, "/opt/trend-investing/adapter/adapter/marketdata")
   import engine_log

   def line_fault(raw):
       # internal/journal/durable_log.go, readLogLine: maxLineBytes excludes the LF.
       limit = 8 << 20
       if len(raw) > limit:
           return f"exceeds {limit} bytes."
       # Count containers from the line's root (internal/journal/repeated_key.go, maxKeyDepth).
       depth = 0
       quoted = escaped = False
       for byte in raw:
           if escaped:
               escaped = False
           elif quoted and byte == ord("\\"):
               escaped = True
           elif byte == ord('"'):
               quoted = not quoted
           elif not quoted and byte in b"[{":
               depth += 1
               if depth > 10000:
                   return "nests deeper than 10000 levels."
           elif not quoted and byte in b"]}":
               depth -= 1

       def finite_number(text):
           value = float(text)
           if not math.isfinite(value):
               raise ValueError
           return value

       # durable-log.md, "A log that repeats a key": check decoded names within each object.
       fault = "is not strict JSON."

       def check_keys(pairs):
           nonlocal fault
           if any(not key.isascii() for key, _ in pairs):
               fault = "states a key outside ASCII."
               raise ValueError
           if len({key.lower() for key, _ in pairs}) != len(pairs):
               fault = "states a key twice."
               raise ValueError
           return [value for _, value in pairs]

       try:
           decoded = json.loads(raw.decode("utf-8"), object_pairs_hook=check_keys,
                                parse_constant=finite_number, parse_float=finite_number, parse_int=finite_number)
           # A lone surrogate escape decodes to a string that cannot be written as UTF-8.
           pending = [decoded]
           while pending:
               value = pending.pop()
               if isinstance(value, list):
                   pending.extend(value)
               elif isinstance(value, str):
                   value.encode("utf-8")
       except (ValueError, RecursionError):
           return fault
       return None

   path = sys.argv[1]
   name = path.rsplit("/", 1)[-1]
   stop = "Keep every file and bring it to a person."
   try:
       log = engine_log.read(path)
       with open(path, "rb") as source:
           raw = source.read()
   except (OSError, ValueError, RecursionError) as err:
       where = f" at line {err.line}" if isinstance(err, engine_log.LogUnreadable) and err.line is not None else ""
       sys.exit(f"STOP: {name} cannot be read{where}. {stop}")
   last = {"sequence": len(log.record_hashes), "record_hash": log.final_hash}
   mark = json.dumps({"stopped": last}, separators=(",", ":")).encode()
   if (log.chain_break is not None or not log.groups or raw.count(b"\n") != log.groups[-1][-1][0] + 1
           or not raw.endswith(b"\n" + mark)):
       sys.exit(f"STOP: {name} does not end in a clean stop's mark after its last commit. {stop}")
   for number, line in enumerate(raw.split(b"\n")[:-1], 1):
       fault = line_fault(line)
       if fault:
           sys.exit(f"STOP: {name} line {number} {fault} {stop}")
   for group in log.groups:
       for number, _, event in group:
           payload = event["payload"]
           if event["type"] == "strategy.target-weight.configuration":
               valid = isinstance(payload, dict)
           elif event["type"] == "risk.reconciliation.result":
               valid = (isinstance(payload, dict) and isinstance(payload.get("classification"), str)
                        and isinstance(payload.get("action"), str))
           else:
               continue
           if not valid:
               sys.exit(f"STOP: {name} line {number} is not in the expected shape. {stop}")
   first = log.groups[0][0][2]
   if first["type"] != "strategy.target-weight.configuration" or first["payload"].get("mode") != "dry-run":
       sys.exit(f"STOP: {name} is not a dry run's log. {stop}")
   print(f"{name} stopped cleanly at sequence {last['sequence']}")
   PY
       echo "TI_RUN=$run" >&2
       printf '%s\n' "$run"
     fi
   )
   ```

   <!-- expect: paper-stop -->
   ```text
   run-2026-10-25b.journal
   run-2026-10-25b.log
   ~ run-2026-10-25b\.log stopped cleanly at sequence [0-9]+
   TI_RUN=run-2026-10-25b
   ```

   Check that `TI_RUN` names the last dry run you stopped and that its log
   and journal are listed. The block saves that name in `latest` for step 5,
   even after step 6 replaces `run.env`. It saves the name only if the log
   ends with a clean stop's mark naming the last commit. The mark must
   follow that commit immediately (ADR 0027, "The marker").
   A journal does not show this, because the engine also writes one when it
   stops itself with an error, and that run gets no mark. A crash, a kill or
   a stop that overran systemd's timeout leaves no mark either. If the block
   prints `does not end in a clean stop's mark`, do not go on: keep every
   file and bring it to a person. It stops the same way for a log whose
   first committed input is not a dry run's configuration (`is not a dry
   run's log`).

   Steps 4 and 10 check every complete line from the header through the
   final commit. Each line may use at most 8 MiB (8,388,608 bytes) before
   the newline (LF). It must be strict UTF-8 JSON. The blocks refuse
   unpaired surrogate escapes in strings, `NaN`, `Infinity`, `-Infinity`
   and numbers that overflow a 64-bit float, such as `1e999`. Nesting
   may reach 10,000 objects and arrays from the line's root. Python may
   stop sooner if it cannot read that deeply. In each object, keys must
   be ASCII and unique after decoding escapes and ignoring letter case
   ([A log that repeats a key](durable-log.md#a-log-that-repeats-a-key)).
   Each configuration must be an object and each reconciliation result
   must be an object with text fields `classification` and `action`.
   On refusal step 4 leaves `latest` empty.

   If the folder has a `run.env`, a journal,
   an approval, an `engine.lock` or a `quarantine` folder but no log, the
   block stops the same way. Only a folder with none of them gives the
   never-run message, and then proceed only if you know this account has
   never run. The reporter's outside heartbeat stops
   with its timer, and Healthchecks pages you after about 20 minutes, so
   keep going to step 11. The paper settings of A5 (`boost.config`,
   `boost.env` and `boost.json`) are read only when the engine or the
   adapter starts: make them now, with both stopped, if they are not made
   yet.
5. **Approve the paper run, naming the dry run's latest log, with its
   starting book.** The dry run already used the first-run approval: its
   step 2 ([first dry-run day](first-dry-run-day.md)) wrote
   `first-run-approval.json`, and its logs are in the engine's folder. So
   do not write a first run's approval again: `operator approve`
   never overwrites an approval file ("already exists"), and the engine
   refuses a first run's approval once the folder holds an earlier run
   ("is a first run's, but ... holds an earlier run"). In IBKR (Client
   Portal or TWS), read the paper account's holdings, share for share, and
   its total cash (`TotalCashValue` in USD, cash including unsettled
   proceeds: the adapter reads IBKR's cash in USD, and `operator approve`
   refuses any other `-currency`). Keep the stopped log, its journal and
   all earlier approvals. Pick a new run name, the UTC close of the first
   session to decide (step 6), and the last settled session (step 8).

   <!-- rehearsed: paper-vars -->
   ```sh
   unset cash positions
   next='run-paper-2026-10-27'
   asof=2026-10-28T20:00:00Z
   settled=2026-10-26
   ```

   Now type `cash=<TotalCashValue>` and `positions=SPY=<shares>` in this
   shell, replacing the placeholders with the figures you just checked.
   List every holding, separated by commas, as in
   [dry-run step 2](first-dry-run-day.md#2-approve-the-first-run-with-its-starting-book).
   Type `positions=none` only if you confirmed there are no holdings.
   Check that the account in A5 matches the engine's configuration. Define
   [`engine_account`](../manual/operator.md#reading-the-account) in this shell
   before running the approval block. If this account has never run
   and the folder has no log, use the first-run exception below instead.

   <!-- rehearsed: paper-approve -->
   ```sh
   ( set -euo pipefail
   : "${latest:?verify the last dry run in step 4}" "${next:?set next first}"
   : "${cash:?set cash to the checked USD TotalCashValue}" "${positions:?set positions to checked holdings or none}"
   if test "$positions" = none; then positions=''; fi
   dir=/var/lib/trend-investing/engines/boost
   account=$(engine_account boost)
   sudo -u ti-trader operator approve -log "$dir/$latest.log" \
     -account "$account" -by owner -positions "$positions" -cash "$cash" -currency USD \
     -out "$dir/approval-$next.json"
   )
   ```

   <!-- expect: paper-approve -->
   ```text
   ~ run-2026-10-25b\.log ends with Boost latched
   ~ the fresh run starts from the book you checked in IBKR.*holdings none, total cash 100000 USD
   ~ wrote /var/lib/trend-investing/engines/boost/approval-run-paper-2026-10-27.json: start the fresh run with -approval
   ```

   The command reads the latch and any incident from the log. Compare
   the printed log name with step 4 and the book with IBKR once more.
   If it reports an incident or refuses the log, follow what it says and `docs/runbooks/durable-log.md`,
   "Start a fresh run after an earlier one", step 3. If it says the kill
   switch was engaged when the log ended, engage it again for Boost before
   step 6, with the command in
   [the kill switch](../manual/states-and-kill-switch.md#the-kill-switch)
   (`operator kill-switch ... -state engaged`): a fresh run starts with the
   kill switch released. Approve right after
   you read the book, with no order working: the approval's time is the
   book's cutoff, so a trade before it is taken as in the book you typed
   and one after it as a change since (`operator approve` refuses an `-at`
   later than now with a starting book). The paper run decides nothing
   until the adapter's first reading after a close matches this book; a
   reading that does not match it is never taken as the book (the engine
   halts on its reconciliation instead; ADR 0019 and ADR 0027, amended
   2026-10-18). If you move shares or cash in or out between two later
   runs, approve each fresh run with the book you then check in IBKR the
   same way.
   **Only when the folder holds no earlier run** (step 4's block printed
   "No earlier log": the account has never run, not even in dry-run) is this a first
   run: approve it with [Boost's first-run approval
   command](../manual/operator.md#an-accounts-first-run) instead, with an
   unused `-out` path matching step 6, `/var/lib/trend-investing/engines/boost/approval-$next.json`.
   On the Mac use the same commands with your local paths.
6. **Write the run file.** Use only the `run.env` block with `TI_RUN=$next`
   in [dry-run recovery](first-dry-run-day.md#if-the-engine-halts-on-its-first-reading).
   Keep step 5's variables. Skip the incident and approval blocks there.
   Check the three lines it prints against your choices from step 5.
   A log is never reused. `TI_AS_OF` must differ from every earlier run's
   start and name the close of the first session to decide. Choose a session after today so that
   the warm-up in step 8 covers only earlier sessions. The last line must
   name the file step 5 wrote,
   `TI_RESTART_ARGS=-approval /var/lib/trend-investing/engines/boost/approval-$next.json`.
   The new `TI_RUN` is the paper run's identity: its log, its journal and
   its own stream folder are named after it.
7. **Start the engine** with [dry-run step 4](first-dry-run-day.md#4-start-the-engine).
   Expect "recorded the owner's approval of a fresh run after
   `$latest.log`" with the log from step 4 or, if step 5
   used `-first-run`, "recorded the owner's approval of the account's
   first run". In either case, confirm the unit is active and the engine
   reports `listening on /run/ti-engine-boost/engine.sock` before going
   on. A refusal is in D12.
8. **Run the new run's warm-up.** A fresh run is never handed the dry run's
   stream folder: its data job's firings refuse it ("run ... has no stream
   yet: run the warm-up once first") until its own warm-up has made its
   folder. For Boost, run the warm-up block of
   `docs/runbooks/first-dry-run-day.md`, "If the engine halts on its first
   reading" (the one using `next`), keeping step 5's variables, and its wait
   (`docs/manual/market-data.md`, "The one-time warm-up"). The dry run's
   recordings are on disk, so it fetches only what is missing and takes
   seconds; on a machine with none it takes about an hour and a half. An
   IRA's momentum run has its own warm-up command instead
   (`docs/manual/market-data.md`, "A job for the IRAs"). Massive's free
   plan serves the previous session from the morning, and the data job
   takes its 403 as "not served yet" until 08:00, so from 08:15 the warm-up
   records up to the previous session; a weekend day works the same way,
   Friday's session being served by then. Run it on the day before the
   session `TI_AS_OF` names, or earlier.
9. **Check the run's stream.** The folder must contain the file for
   `settled` before you start the adapter. A missing folder blocks startup.

   <!-- rehearsed: paper-stream -->
   ```sh
   ( set -euo pipefail
   folder=/var/lib/trend-investing/data/streams/boost/${next:?set next first}
   sudo ls "$folder/"
   sudo test -s "$folder/boost-${settled:?set settled first}.jsonl"
   )
   ```

   <!-- expect: paper-stream -->
   ```text
   boost-2026-10-26.jsonl
   ```

10. **Check the executions proof, then start the adapter.** The adapter
    can wait for proof until 09:00 New York. Start its five-minute
    readiness check only with proof in hand. If the proof check fails,
    leave the adapter stopped, correct the Flex setup above and repeat
    this step after a successful reading. If there was a trade after the
    close, stop and [reconcile](reconciliation.md). If Bash already
    declares a variable the block needs for readiness or cleanup, the
    block stops before starting the adapter. Follow the instructions
    in the `STOP` line.

    The block reads the start's systemd ID (`InvocationID`) and uses it
    to read only that start's journal. Check the output for your run
    name, position count and last close. The block looks for the close
    up to 60 times, waiting five seconds after each miss. An error
    reading or searching the journal ends the check immediately.
    A reconnect during the warm-up reconciles again (step 12). Before
    restarting the timers, require every committed reconciliation to
    match and check that the engine recorded no Degraded or Halted state.

    The paper log must pass the line and payload checks in step 4 and end
    with the newline of its last commit. If the reader finds a broken
    record chain, the block reports `damaged log` before checking the
    ending or comparing the bytes before and after the read. Even a new
    commit during the read stops the check without a retry. This relies
    on the engine being the only writer and appending each group in one write
    ([ADR 0027](../adr/0027-a-live-run-streams-a-durable-log-and-sends-nothing-it-has-not-flushed.md),
    §1 "A durable log beside the journal", §2 "The log format" and
    §3 "The fsync policy").
    A rewrite that restores the original bytes between reads would escape
    the comparison.

    After checking the paper log, the block asks systemd for the state
    and start ID together. It prints the final
    `classification=matched action=continue` line only if the same
    start is still `active`.
    A restart, a reload still in progress or an unreadable reply stops
    the block even if the earlier journal and log checks passed.

    A failed check ends the block. If the start itself fails, or any check
    after it fails, or you press Ctrl-C during the wait, the block runs
    `sudo systemctl stop ti-adapter-boost` and
    `sudo systemctl reset-failed ti-adapter-boost`
    once each, reads the adapter's `ActiveState` once and prints one
    `STOP: the paper start failed` line with the exit code of each and the
    state. It names a state only if the read exits 0 and prints exactly
    one of `active`, `inactive`, `failed`, `activating`, `deactivating`,
    `reloading` or `maintenance` followed by a single newline. Otherwise
    it reports `ActiveState unreadable`. It keeps the failure's exit code
    (130 for Ctrl-C). It does not stop the Gateway healer and does not say the
    adapter is stopped: the adapter may still be running, or its healer
    may start it again. After that line, or any other `STOP`, stop here.
    Don't start anything else and leave the timers stopped. Keep every
    file and bring it to a person. Follow the
    [hand check](../manual/server.md#checking-the-adapter-and-its-healer-by-hand)
    for `ti-adapter-boost.service` and its Gateway healer
    (`ti-gateway-heal@ti-adapter-boost.service.service`). Remember that
    before anyone leaves, the healer must read loaded and inactive, a job
    query must show no job, and then the adapter must read loaded and
    inactive; on any other reading change nothing and ask a person.

    <!-- rehearsed: paper-adapter -->
    ```sh
    ( set -euo pipefail
    : "${settled:?set settled first}" "${next:?set next first}"
    today=$(TZ=America/New_York date +%F)
    sudo -u ti-trader python3 -I - "$settled" "$today" <<'PY'
    import json
    import sys
    from datetime import date, datetime
    sys.path.insert(0, "/opt/trend-investing/adapter/adapter/ibkr")
    import flex

    day = date.fromisoformat(sys.argv[1])
    midnight = datetime.fromisoformat(sys.argv[2]).replace(tzinfo=flex.NEW_YORK)
    close = flex.nyse_calendar.session_close(day)
    with open("/etc/trend-investing/engines/boost.config") as config:
        account = json.load(config)["account_id"]
    try:
        proof = flex.read_executions("/var/lib/trend-investing/flex/boost/executions.json", account)
    except flex.StatementRefused as err:
        sys.exit(f"STOP: check ti-flex@boost and the account. {err}")
    if (not proof or proof.state != flex.PROOF_READ or proof.from_day > day or proof.covered_until < midnight):
        sys.exit(f"STOP: check ti-flex@boost and the Flex Trade Confirmation query for {day} through {midnight}")
    if any(at >= close for _, at in proof.executions):
        sys.exit("STOP: Flex lists a trade at or after the close. Reconcile before proceeding.")
    print("Flex proof covers", day, "through", midnight)
    PY
    stop_adapter() {
      trap '' INT PIPE
      trap - EXIT
      set +e
      shopt -u nocasematch
      b4_status=$1
      test "$b4_status" != 0 || b4_status=1
      sudo systemctl stop ti-adapter-boost
      b4_stop_exit=$?
      sudo systemctl reset-failed ti-adapter-boost
      b4_reset_exit=$?
      # Make NUL visible and guard the final newline from Bash's command substitution.
      # Report systemctl's status if it failed, otherwise tr's. Only append x if both
      # succeeded, so even a disabled return cannot make a failed read look valid.
      # tr, set, return and printf bypass shell functions, and [[ cannot be one
      # (first-paper-order.md step 10).
      b4_state=$(systemctl show -p ActiveState --value ti-adapter-boost | LC_ALL=C builtin command tr '\0' '?'
        builtin set -- "${PIPESTATUS[@]}"
        if [[ $1 != 0 ]]; then
          builtin return "$1"
        elif [[ $2 != 0 ]]; then
          builtin return "$2"
        else
          builtin printf x
        fi)
      b4_read_exit=$?
      case "$b4_read_exit $b4_state" in
        $'0 active\nx' | $'0 inactive\nx' | $'0 failed\nx' | $'0 activating\nx' | \
        $'0 deactivating\nx' | $'0 reloading\nx' | $'0 maintenance\nx')
          b4_state="ActiveState=${b4_state%$'\nx'}" ;;
        *) b4_state="ActiveState unreadable" ;;
      esac
      echo "STOP: the paper start failed (exit $b4_status). stop exit $b4_stop_exit, reset-failed exit $b4_reset_exit, $b4_state (exit $b4_read_exit). The adapter may still be running or may be started again by its Gateway healer (ti-gateway-heal@ti-adapter-boost.service.service). Stop here, keep every file and ask a person. Follow the hand check in docs/manual/server.md, section 'Checking the adapter and its healer by hand', and remember that before anyone leaves, the healer must read loaded and inactive, a job query must show no job, and then the adapter must read loaded and inactive; on any other reading change nothing and ask a person." >&2
      exit "$b4_status"
    }
    if ! builtin declare -p BASH_VERSINFO >/dev/null 2>&1; then
      { echo "STOP: cannot check shell variables with Bash's declare builtin. Keep every file and ask a person. If cleared to retry, open a fresh Bash login and restore next from TI_RUN in run.env and settled from the session checked in step 9 before rerunning only step 10." >&2 || true; }
      exit 1
    fi
    check_b4_name() {
      if builtin declare -p "$1" >/dev/null 2>&1; then
        { echo "STOP: a shell variable named $1 is already declared. Keep every file and ask a person. If cleared to retry, open a fresh Bash login and restore next from TI_RUN in run.env and settled from the session checked in step 9 before rerunning only step 10." >&2 || true; }
        exit 1
      fi
    }
    check_b4_name b4_name
    for b4_name in b4_status b4_stop_exit b4_reset_exit b4_state b4_read_exit invocation both seen close b4_i; do
      check_b4_name "$b4_name"
    done
    b4_status= b4_stop_exit= b4_reset_exit= b4_state= b4_read_exit=
    builtin shopt -u nocasematch
    trap '' PIPE
    trap 'stop_adapter "$?"' EXIT
    trap 'stop_adapter 130' INT
    sudo systemctl start ti-adapter-boost
    invocation=$(systemctl show -p InvocationID --value ti-adapter-boost | LC_ALL=C builtin command tr '\0' '?'
      builtin set -- "${PIPESTATUS[@]}"
      if [[ $1 != 0 ]]; then
        builtin exit "$1"
      elif [[ $2 != 0 ]]; then
        builtin exit "$2"
      else
        builtin printf x
      fi) || {
      builtin set -- "$?"
      { echo "STOP: cannot read this adapter start's invocation." >&2 || true; }
      builtin exit "$1"
    }
    [[ $invocation =~ ^[0123456789abcdef]{32}$'\n'x$ ]] || {
      { echo "STOP: cannot read this adapter start's invocation." >&2 || true; }
      builtin exit 1
    }
    invocation=${invocation%$'\n'x}
    close="input=marketdata:session-closed:$settled type=market.session.closed answered with"
    seen=
    for ((b4_i = 0; b4_i < 60; b4_i++)); do
      systemctl is-active --quiet ti-adapter-boost || exit
      seen=$(sudo journalctl _SYSTEMD_INVOCATION_ID="$invocation" --no-pager -o cat)
      if grep -F -- "$close" <<<"$seen" >/dev/null; then
        break
      else
        builtin set -- "$?"
        [[ $1 == 1 ]] || builtin exit "$1"
      fi
      sleep 5
    done
    systemctl is-active ti-adapter-boost
    grep -F -- "$close" <<<"$seen" >/dev/null || {
      builtin set -- "$?"
      [[ $1 == 1 ]] || builtin exit "$1"
      { echo "STOP: no $settled close. Check sudo journalctl -u ti-adapter-boost -n 30 and ti-flex@boost midnight coverage." >&2 || true; }
      builtin exit 1
    }
    grep -E 'adapter starting|connecting host|link connected|account values ended|reconciled|stopped|refused' <<<"$seen"
    grep -F "ibkr stream queued run=$next " <<<"$seen"
    grep -F 'type=account.reconciliation answered with 1 decisions risk.reconciliation.result' <<<"$seen"
    grep -F "$close" <<<"$seen"
    sudo -u ti-trader python3 -I - "/var/lib/trend-investing/engines/boost/$next.log" <<'PY'
    import json
    import math
    import sys
    sys.path.insert(0, "/opt/trend-investing/adapter/adapter/marketdata")
    import engine_log

    def line_fault(raw):
        # internal/journal/durable_log.go, readLogLine: maxLineBytes excludes the LF.
        limit = 8 << 20
        if len(raw) > limit:
            return f"exceeds {limit} bytes."
        # Count containers from the line's root (internal/journal/repeated_key.go, maxKeyDepth).
        depth = 0
        quoted = escaped = False
        for byte in raw:
            if escaped:
                escaped = False
            elif quoted and byte == ord("\\"):
                escaped = True
            elif byte == ord('"'):
                quoted = not quoted
            elif not quoted and byte in b"[{":
                depth += 1
                if depth > 10000:
                    return "nests deeper than 10000 levels."
            elif not quoted and byte in b"]}":
                depth -= 1

        def finite_number(text):
            value = float(text)
            if not math.isfinite(value):
                raise ValueError
            return value

        # durable-log.md, "A log that repeats a key": check decoded names within each object.
        fault = "is not strict JSON."

        def check_keys(pairs):
            nonlocal fault
            if any(not key.isascii() for key, _ in pairs):
                fault = "states a key outside ASCII."
                raise ValueError
            if len({key.lower() for key, _ in pairs}) != len(pairs):
                fault = "states a key twice."
                raise ValueError
            return [value for _, value in pairs]

        try:
            decoded = json.loads(raw.decode("utf-8"), object_pairs_hook=check_keys,
                                 parse_constant=finite_number, parse_float=finite_number, parse_int=finite_number)
            # A lone surrogate escape decodes to a string that cannot be written as UTF-8.
            pending = [decoded]
            while pending:
                value = pending.pop()
                if isinstance(value, list):
                    pending.extend(value)
                elif isinstance(value, str):
                    value.encode("utf-8")
        except (ValueError, RecursionError):
            return fault
        return None

    path = sys.argv[1]
    name = path.rsplit("/", 1)[-1]
    try:
        with open(path, "rb") as source:
            before = source.read()
        log = engine_log.read(path)
        with open(path, "rb") as source:
            after = source.read()
    except (OSError, ValueError, RecursionError) as err:
        where = f" at line {err.line}" if isinstance(err, engine_log.LogUnreadable) and err.line is not None else ""
        sys.exit(f"STOP: {name} cannot be read{where}.")
    if log.chain_break is not None:
        sys.exit(f"STOP: damaged log {name} (broken record chain).")
    if (before != after or not after.endswith(b"\n") or not log.groups
            or after.count(b"\n") != log.groups[-1][-1][0] + 1):
        sys.exit(f"STOP: {name} changed while it was read or does not end at its last commit.")
    for number, line in enumerate(after.split(b"\n")[:-1], 1):
        fault = line_fault(line)
        if fault:
            sys.exit(f"STOP: {name} line {number} {fault}")
    for group in log.groups:
        for number, _, event in group:
            payload = event["payload"]
            if event["type"] == "strategy.target-weight.configuration":
                valid = isinstance(payload, dict)
            elif event["type"] == "risk.reconciliation.result":
                valid = (isinstance(payload, dict) and isinstance(payload.get("classification"), str)
                         and isinstance(payload.get("action"), str))
            else:
                continue
            if not valid:
                sys.exit(f"STOP: {name} line {number} is not in the expected shape.")
    readings = [g for g in log.groups if g[0][2]["type"] == "account.reconciliation"]
    if not readings:
        sys.exit("STOP: missing committed reconciliation")
    for reading in readings:
        results = [d["payload"] for _, _, d in reading[1:] if d["type"] == "risk.reconciliation.result"]
        if [(r["classification"], r["action"]) for r in results] != [("matched", "continue")]:
            sys.exit("STOP: a committed reconciliation did not match. Check the approved book against IBKR.")
    if any(d["type"] == "strategy.engine.state" for g in log.groups for _, _, d in g[1:]):
        sys.exit("STOP: the engine recorded Degraded or Halted. Follow its incident before going on.")
    PY
    both=$(systemctl show -p ActiveState -p InvocationID ti-adapter-boost | LC_ALL=C builtin command tr '\0' '?'
      builtin set -- "${PIPESTATUS[@]}"
      if [[ $1 != 0 ]]; then
        builtin exit "$1"
      elif [[ $2 != 0 ]]; then
        builtin exit "$2"
      else
        builtin printf x
      fi) || {
      builtin set -- "$?"
      { echo "STOP: cannot confirm the same adapter start is still active." >&2 || true; }
      builtin exit "$1"
    }
    case "$both" in
      "ActiveState=active"$'\n'"InvocationID=$invocation"$'\n'x | \
      "InvocationID=$invocation"$'\n'"ActiveState=active"$'\n'x) ;;
      *)
        { echo "STOP: cannot confirm the same adapter start is still active." >&2 || true; }
        builtin exit 1 ;;
    esac
    echo 'risk.reconciliation.result classification=matched action=continue'
    trap - EXIT INT
    )
    ```

    <!-- expect: paper-adapter -->
    ```text
    Flex proof covers 2026-10-26 through 2026-10-27 00:00:00-04:00
    active
    ~ ibkr adapter starting mode=paper client_id=11 sending=on
    ~ ibkr connecting host=127.0.0.1 port=4002 client_id=11
    ~ ibkr link connected
    ~ ibkr account values ended
    ~ ibkr reconciled client_id=11 positions=0 open_orders=0 executions=0
    ~ ibkr stream queued run=run-paper-2026-10-27 files=boost-2026-10-26.jsonl inputs=[0-9]+
    ~ type=account.reconciliation answered with 1 decisions risk.reconciliation.result
    ~ input=marketdata:session-closed:2026-10-26 type=market.session.closed answered with
    risk.reconciliation.result classification=matched action=continue
    ```

11. **Start the two timers again.** The data job now follows the new
    run and the reporter its new log by `run.env`.

    <!-- rehearsed: paper-timers -->
    ```sh
    ( set -euo pipefail
    sudo systemctl start ti-data.timer ti-reporter@boost.timer
    systemctl is-active ti-data.timer ti-reporter@boost.timer
    )
    ```

    <!-- expect: paper-timers -->
    ```text
    active
    active
    ```

12. Confirm the engine's log begins with the paper configuration and the
    approval of step 5 (its starting book), and that the
    adapter says it connected on 4002, read the account's balances in full
    and matched IBKR's open orders and today's trades to the orders the
    engine released ("[reconciled](../manual/glossary.md)", the adapter's matching) before anything else. The adapter does this on
    every start and reconnect (ADR 0025 point 5), and, once the engine
    holds an account snapshot, sends IBKR's positions and cash for the
    engine to reconcile against its book. On a fresh start look for the
    `type=account.reconciliation` reply in step 10 and a
    `risk.reconciliation.result` of `matched` and `continue` from the engine's log.
    On reconnect the adapter logs `ibkr reconciliation recorded for the engine`.

**After a crash, resume instead.** None of steps 4 to 11 is for an engine
that crashed while paper runs: keep `TI_AS_OF`, write no approval, and run
no warm-up for the new name; follow `docs/runbooks/durable-log.md`,
"Resume after a crash".

**Each morning from then on.** The first session the paper run decides
arrives in its own file the morning after it, from 06:05, and is delivered
behind that morning's reading. Each weekday morning the Flex reader runs
at 05:30 (again at 06:30 and 07:30) and writes its executions proof, and
the data job writes the previous session's file at 06:05 (again at 07:05
and 08:05). The adapter, left running, delivers each file within seconds
behind one reading of the account that morning. That reading stands for
the account as of the close when nothing is working at IBKR, the proof
shows nothing executed from the close to midnight, IBKR's own list shows
nothing since, and nothing is recorded after the close
(`docs/manual/paper-trading.md`, "A paper day"). If the proof is not there
yet, the delivery waits for the Flex reader's next firing until 09:00;
after 09:00 a delivery without the proof is withheld at once. A reading
that has its proof still stands for the close until the next session opens
(09:30). An order the engine releases is sent that morning, as a DAY order
for that day. The engine and the adapter are never started or restarted by
systemd on its own; every start is yours.

**IBKR market data is not needed.** SPY's mark is the day's official
close from the data job; IBKR's last price is recorded beside it, and the
price band compares a buy with it when it is there. If the paper login has
no market data for SPY, the band compares the close with itself and always
passes, and nothing else changes.

The adapter's startup command, its options and its service unit are in
[paper trading](../manual/paper-trading.md), "Starting the adapter".

### B5. What the first order is [AFTER SECOND HALF]

One order, from the Boost engine on the paper account:

- **One whole-share SPY limit order**, time in force **DAY** (good for the
  session it was released in). No market orders, no part shares, no other
  time in force (ADR 0022; ADR 0026 point 2).
- **Its size** is whatever the strategy decides on the paper account's
  balance, then limited by the hard limits (ADR 0026 point 3). A new paper
  account has a large simulated balance, so the size in shares may look big
  next to your real accounts; it is still simulated cash. Read the balance
  before the run so the size is no surprise.
- **It is sent at most once.** The engine writes the order to its durable log
  first and releases it marked `send: true`. The adapter then writes "about to
  send" on disk, sends it under IBKR's next order number, then writes "sent".
  The order's client order ID travels to IBKR as its order reference
  (`orderRef`).
- **When it goes out.** If the link is down, the order waits. It can go
  out once the link is back and matched, more than 5 minutes before its
  session's close. If the session ends before the adapter can send it,
  the relay retires it automatically. See [D1](#d1-expiry-and-refusal).
  If sending may have started, follow [D2](#d2-the-program-stopped-while-sending)
  even if the session has since ended.

### B6. What gets journalled [AFTER SECOND HALF]

| Where | What you will find |
| --- | --- |
| The engine's durable log (`-log`, in `/var/lib/trend-investing/engines/boost/`) | the order released with `mode: paper` and `send: true`; then each report IBKR sent, as the engine read it |
| IBKR's reports, as records | an order-lifecycle record each time the order's state changes (working, cancelling, cancelled or refused, with IBKR's reason), and one fill record for each execution, with shares, price, IBKR's commission and IBKR's time. A fill is recorded only once IBKR's commission report arrives |
| The adapter's own files beside its pending file (the file's name followed by a suffix) | `.handover` (the "about to send" and "sent" marks), `.handover.decisions` (retirements and your `relay.py resolve` decisions), `.refused` (an order the sender refused and why), `.corrections` and `.late-fills` (your acknowledgements) |
| The adapter's held-reports file, `PENDING_FILE.held` (the pending file's name followed by `.held`; on the server `/var/lib/trend-investing/adapters/boost/pending.json.held`) | a cancellation or refusal waiting for a fill's commission before it is recorded |

You never edit any of these files by hand. The adapter reads them strictly
and stops on a value it does not know.

### B7. How a reconnect is proven not to resend [AFTER SECOND HALF]

The rule is in the manual (`docs/manual/paper-trading.md`) and in
`docs/manual/redelivery.md`: on every reconnect the adapter reconnects with
the same client ID, reads the account's balances in full and matches IBKR's
open orders and today's trades to its own records **before** anything else is
sent. An order already marked "sent",
or one IBKR shows as open or executed, is never sent again. The code's tests
(`adapter/ibkr/tests/test_paper.py`, against the fake) include a reconnect
that never resends and a crash between the send and its mark that never
resends.

Prove it for real, once, in paper, after the first order has been accepted:

1. Note the order's number of appearances: IBKR's order history shows the
   order once, with your client order ID as its order reference.
2. Cause a reconnect: `sudo systemctl restart ti-gateway` (this drops the
   link; approve the phone prompt if it comes), or stop and start the adapter.
3. Wait until the adapter says it has matched IBKR again.
4. Look again: IBKR's order history still shows **one** order with that
   reference, and the journal shows the order released once and no second
   "about to send" for it. Both must hold. If either does not, stop the
   adapter and go to part D.

## C. What to check afterwards

Check in this order, and compare the three: they must agree.

1. **IBKR's own order history.** In Client Portal or the mobile app, switched
   to the paper account: Orders (include cancelled ones). Find the SPY order:
   side, quantity, limit price, DAY, status, and the order reference. The
   order reference must equal the client order ID in the engine's log.
2. **The journal, with `journal-query`** (`docs/manual/journal-query.md`), on
   the engine's durable log:

   On the server, which has no Go, run the installed program as the engine's
   user. `<TI_RUN>` is the run's name from `run.env` (B4):

   ```sh
   # planned, released, IBKR's lifecycle changes
   sudo -u ti-trader journal-query orders /var/lib/trend-investing/engines/boost/<TI_RUN>.log
   # each fill, its order and execution IDs, and the engine's answer; count only `accepted` rows
   sudo -u ti-trader journal-query fills /var/lib/trend-investing/engines/boost/<TI_RUN>.log
   # nothing expected
   sudo -u ti-trader journal-query refusals /var/lib/trend-investing/engines/boost/<TI_RUN>.log
   # holding rebuilt from the fills
   sudo -u ti-trader journal-query positions /var/lib/trend-investing/engines/boost/<TI_RUN>.log
   # fills against the account snapshots; it fails on an empty log or a torn (uncommitted) tail
   sudo -u ti-trader journal-query reconcile /var/lib/trend-investing/engines/boost/<TI_RUN>.log
   ```

   From a developer checkout only (for example on the Mac mini), from the
   repository root:

   ```sh
   go run ./cmd/journal-query <report> <durable log>
   ```

   A paper run is not registered, so it has no registry anchor and there is no
   `-final-hash` here: the flag checks the end-of-run journal of a registered
   backtest (retired, ADR 0029) against `artefacts.final_record_hash` in its registry entry, and
   refuses a durable log (`docs/manual/journal-query.md`).

   The order's quantity and limit match IBKR's; the fills add up to the
   quantity IBKR shows executed; the commission on each fill is IBKR's own
   figure; `refusals` shows nothing for this order. Before the first account snapshot
   after the order, `journal-query reconcile` fails with "compared nothing"
   (or "fills not yet covered by a snapshot"): that is the expected result
   then. It also fails on an empty log or on a torn (uncommitted) tail. It does
   not detect a durable log that lost whole committed groups from its end: no
   `journal-query` check does, so a clean reconcile does not prove the log is
   the whole run. Treat each failure as no evidence, not as a clean result.
3. **The reporter's alerts** (`docs/manual/alerts-and-dashboard.md`). An
   urgent alert "order … not acknowledged" means IBKR had not answered within
   the allowed time (`docs/manual/order-lifecycle.md`); one "order …
   acknowledged" follows when it does. Any urgent alert about a refusal, a
   state change or a report the engine could not read during this test is a
   finding: read it and part D before the next session.
4. **The morning reconciliation** (`docs/manual/reconciliation.md`): the next
   morning IBKR's positions and cash match the book. A difference puts the
   account in Degraded or Halted; follow `docs/runbooks/reconciliation.md`.

When the order is filled, reconciled and the reconnect proof (B7) passed, the
first paper order is done. Leave the Read-Only API off while paper trading
runs (owner decision of 2026-11-24): turning it back on would refuse every
later paper order. Turn it back on only if you stop paper sending for good: on
the server set `TWS_READONLY_API=yes` in `ibkr-login-joint.env` and `sudo
systemctl restart ti-gateway`, and the same in `ibkr-login-trad-ira.env` with
`sudo systemctl restart ti-gateway@trad-ira` for the Traditional IRA's Gateway,
which also sends paper orders; on the Mac tick Read-Only API in Gateway's
settings. While it stays off, the guards are IBC's `reject` setting, the
server's `ti_gateway_guard` nftables table, the Tailscale rules from B4, and,
against a stray start, the adapter's `paper_sending_enabled` switch and the
paper-account checks (`docs/manual/paper-trading.md`, "What sends"). Record the
result: which machine, which Gateway and API builds, the date, and what you
saw. Phase 4 continues from here with the
daily checks (plan section 9).

## D. What can go wrong, and what to do

This part is written for someone who does not read code. The program is
built to stop and send nothing more whenever it cannot be sure what
happened. A stopped program costs nothing in a paper account, so a stop is
not an emergency. The full list is "What can go wrong, and what the program
does" in `docs/manual/paper-trading.md`.

**Four rules for every stop**

1. Do not place the order by hand at IBKR.
2. Stop the adapter first (the commands below refuse to run while it is
   running).
3. Never edit a journal, a `.handover` file or any number to make things
   look right.
4. If you are unsure, stop, look in IBKR, change nothing and ask.

**PENDING_FILE** is the adapter's pending file. Use the path from its
start command, without a suffix such as `.handover`. **ENGINE_LOG** is the engine's
`-log` file, the `<TI_RUN>.log` in `/var/lib/trend-investing/engines/boost/`
(B4). **CLIENT_ORDER_ID** is the order's tag, shown in the stop message and
in IBKR as the order's reference. Replace the capitals and give your own
reason. On the server, run the relay commands from
`/opt/trend-investing/adapter` as the file owner, `ti-trader`, as shown below.
The commands refuse root and other users without changing any files.

### D1. Expiry and refusal

**If the order may have reached IBKR, go straight to [D2](#d2-the-program-stopped-while-sending).**

**Ordinary expiry.** Before marking an order "about to send", the relay
checks IBKR. If an open order or execution carries that `orderRef`, the
relay treats the order as sent. For an unsent order the sender checks
the session. The cut-off is 5 minutes before that session's close,
including on early closes. If the sender sees a past date or the order
reaches it at or after the cut-off, the relay retires it automatically.

The relay queues `execution.order.retired` for the engine. Look for
`reason` set to `session over` and `retired_by` set to `adapter`. It records the
retirement in `PENDING_FILE.handover.decisions`, marks the order never
sent and goes on. You get the routine notice
`<account>: order <id> retired (session over)`. Nothing was cancelled at
IBKR. Boost treats the order as unfilled and can plan again at its next
decision (ADR 0026, point 2). Before acting, check IBKR open orders and
executions by `orderRef` (the client order ID): the order may have reached
IBKR. **Never approve a fresh run on this notice alone**, and heed any page
saying approval from this history is blocked. If IBKR shows nothing under
that `orderRef`, no command or fresh run is needed, and do not use `resolve`,
`retire` or a clearance for this notice. If IBKR shows an order under that
`orderRef`, the retirement was wrong: go to
[D2](#d2-the-program-stopped-while-sending), then follow
[re-delivery](../manual/redelivery.md) and reconcile. If the link failed,
still investigate the outage (D6).

#### A persistent refusal

If the adapter stops at an order it refused before "about to send" (for
example "can never be sent as it stands" or "has no session it was
released in"), read `PENDING_FILE.refused`. After a hard-limit refusal such as
`adapter-limit:price-band`, the relay checks the limit first on restart,
even after the session ends. While the check fails, the adapter stops
at the same order. You may get an urgent "order ... not acknowledged"
page. Find the cause and report the defect. Do not wait
for expiry or change the limit to get past it (ADR 0026, point 3).

For `adapter-limit:configuration`, fix `--engine-config` to point to the
engine's own configuration and restart the adapter. Do not retire an order
for a file fault. A temporary link failure also needs no settlement.

**Before either command below**, stop the adapter. Check IBKR's open
orders, executions and order history, including cancellations. If you see
the order or cannot rule out a send, stop and follow D2. An input must
still be waiting in `PENDING_FILE`. Its ID and the client order ID must
both match the recorded refusal. The order must have **no hand-over mark**
in `PENDING_FILE.handover`. Check `unsendable` in `PENDING_FILE.refused`.
If any check fails or the record is unclear, stop for a person.

- **`unsendable` is `true`.** Only the owner can retire this order.
  This covers a hard-limit refusal or an order IBKR cannot accept as
  written, such as a missing contract number. After investigating, run
  this as the file owner, never as root. Replace NAME with your own
  name. The relay refuses the name `adapter`.

  ```sh
  sudo -u ti-trader python3 adapter/ibkr/relay.py retire PENDING_FILE CLIENT_ORDER_ID --by "NAME" --reason "what was wrong and what you fixed"
  ```

  The relay refuses `--never-sent` here. It queues `execution.order.retired`
  with reason `owner retired`. Restart the adapter. It checks IBKR
  again before passing over the order. See
  [owner retirement](../manual/operator.md#retiring-an-order-the-adapter-can-never-send).

- **`unsendable` is `false`.** Fix a temporary cause and restart the
  adapter. Use this command only if the refusal will persist and you
  know the order must never go out. One example is a release whose
  session cannot be determined even from the log.

  ```sh
  sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE CLIENT_ORDER_ID --never-sent --reason "why this order can never go out"
  ```

  The relay records your reason and marks the order never sent.
  It tells the engine nothing. Follow the Boost steps below.

#### Boost clearance

Only clear an order you know was never sent, after `--never-sent` or a
confirmed `--not-handed-over` (D2). Never clear a retirement.
Boost accepts only a matching order that is still undecided and has no
venue order ID. Even a submission report or an open-order listing can
give it that ID. If any report suggests IBKR received it, even a report
the engine refused, stop for a person.

Use [`operator rebalance-cleared`](../manual/operator.md#a-rebalance-clearance)
to record `operator.rebalance.cleared` (ADR 0026, point 2, "Boost").
Name the Boost account, the decision and the one order it released.
Restart the adapter so the engine can read the clearance before its next
new input. Check the engine's log and operator notes for a refusal.
If you cannot confirm acceptance, stop for a person.

Boost moves the order from `undecided_orders` to `cleared_orders`.
It counts as neither accepted nor rejected. The order stays released.
A sell still counts as being sold. A buy is not planned again. Resuming
the run preserves this state. [Reconcile the account](reconciliation.md) and
[start a fresh run you approve](durable-log.md#start-a-fresh-run-after-an-earlier-one).
If IBKR later reports a fill or status for that order, Boost refuses
the report. Stop for a person and reconcile.

### D2. The program stopped while sending

**Check IBKR's open orders and executions first.** Keep the adapter
stopped. Look for CLIENT_ORDER_ID as `orderRef`. Check order and trade
history for every day since release, including cancelled and expired
orders. A message saying the order "was being handed to the broker when
the adapter stopped" means it may have reached IBKR. Today's lists alone
cannot rule that out.

**Never use `--never-sent` or `retire` for a marked order. Do not clear
a Boost order that may have reached IBKR.** If the evidence is incomplete
or conflicts, stop for a person. Do not resend or guess.

- **IBKR shows the order in any form**, even cancelled. Never resend it.
  If already marked `sent`, there is nothing to resolve. For a stopped
  hand-over, mark it sent. This also applies if the relay stopped because
  IBKR showed an order previously marked never sent.

  ```sh
  sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE CLIENT_ORDER_ID --sent --reason "what IBKR showed"
  ```

  Reconcile with IBKR. The command does not tell the engine of a
  cancellation or expiry.
- **IBKR shows no trace and the adapter recorded that nothing reached
  Gateway.** Only with the `handing-over` mark and a matching entry for
  this input and order in `PENDING_FILE.not-handed-over` can you use
  `--not-handed-over` in place of `--sent` on any day. Use it if the order must
  never go out. For Boost, then follow [Boost clearance](#boost-clearance).
  Without this proof, never claim the order was never sent.
- **No trace and a resend is still wanted.** Only consider `--resend`
  for an order marked `handing-over` in its own session today. First
  rule out any trace at IBKR. If in doubt, stop for a person. Use the command above
  with `--resend` in place of `--sent`. It permits the original limit
  only. For an order released by a fill, cancellation or refusal, add
  `--journal ENGINE_LOG`. Restart that day more than 5 minutes before
  the close. If you find the order at IBKR before restarting, withdraw
  permission with `--sent`.
- **The session has passed.** Never resend. A resend permission expires
  with its day and the relay stops again. Check the full history again.
  If there is no trace and no proof of a stop before placement, follow
  the adapter manual's `--sent` procedure to prevent another send.
  Record exactly what you found.
  This does not prove delivery or allow a Boost clearance.

For a missing report or a hand-over still unresolved, keep the adapter
stopped and follow the [adapter's settlement steps](../manual/ibkr-adapter.md#every-stop-and-the-command-that-settles-it)
and [engine checks](../manual/ibkr-adapter.md#the-engine-side-of-an-order-ibkr-will-never-report-on).
If unsure, stop for a person.

### D3. IBKR reported the same trade twice

- **What you will see:** the adapter stops at every start, with a message
  naming two execution IDs that differ only at the end.
- **What it means:** IBKR corrected a trade it already reported. Recording
  it would count the shares twice, so the program refuses until you say you
  have looked.
- **What to do:** with the adapter stopped, check the trades in IBKR, then
  run this (both IDs are in the stop message; replace ENGINE_LOG,
  CORRECTED_EXEC_ID and ORIGINAL_EXEC_ID):

  ```sh
  sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-correction PENDING_FILE --journal ENGINE_LOG CORRECTED_EXEC_ID --corrects ORIGINAL_EXEC_ID --reason "what IBKR shows"
  ```

  The repeat is never recorded as a fill. Reconcile the account before
  starting again. If the message says the original "was never recorded as a
  fill", acknowledging cannot help: reconcile by hand first.

### D4. IBKR reported a trade or a changed status on a closed order

- **What you will see:** the adapter stops (at every start that day, for a
  trade) after IBKR reports a trade or status on an order the program had
  already recorded as cancelled or refused.
- **What it means:** IBKR's report contradicts the program's record, and the
  engine will not record a contradiction.
- **What to do:** keep the adapter stopped. Match the stop message to the
  [adapter manual's two procedures](../manual/ibkr-adapter.md#every-stop-and-the-command-that-settles-it)
  (`adapter/ibkr/reports.py`, `adapter/ibkr/relay.py`).
  - **Trade ("after the order was recorded as").** Check the trade in IBKR.
    Use only that trade's execution ID from the stop message for `EXEC_ID`.
    Never substitute an order ID.

    ```sh
    sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-late-fill PENDING_FILE --journal ENGINE_LOG EXEC_ID --after CLIENT_ORDER_ID --reason "what IBKR shows"
    ```

    The engine records no fill for the trade, so [reconcile the account](reconciliation.md).
  - **Status only ("after reporting it").** Leave delivery stopped. Check
    IBKR's order and execution history and [reconcile the account](reconciliation.md).
    There is no execution ID. Do not run `acknowledge-late-fill`.

### D5. The login does not manage the account

- **What you will see:** "is not among the accounts this IBKR login
  manages".
- **What it means:** the Gateway is logged in to a different IBKR account
  than the one in the configuration, so the program treats the link as not
  matched and sends nothing.
- **What to do:** compare the account number in the configurations with the
  paper account the Gateway logged in to (A3, A5). Most often the live login
  was used, or the number has a typo. A corrected account is a new
  configuration and a new run. No command is needed.

### D6. The connection to the Gateway is down

- **What you will see:** nothing goes out and nothing comes back; the
  engines hold their decisions until fresh data returns.
- **What it means:** the adapter cannot reach the Gateway, or the Gateway
  cannot reach IBKR (often the weekly phone approval).
- **What to do:** follow `docs/runbooks/gateway-login.md` and the Lightsail
  runbook's "Reconnect drill". Do not retry a bad password in a loop: IBKR
  locks the login. After a drop the adapter reconnects, matches IBKR's
  records, and does not resend (B7).

### D7. Another program uses the same client ID

- **What you will see:** IBKR error code 326.
- **What it means:** two programs are connected under one client ID. The
  adapter does not retry or pick another.
- **What to do:** stop the other program. Each engine has one ID (Boost is
  11).

### D8. IBKR refused the order

- **What you will see:** an order that ended as refused, with IBKR's reason.
- **What it means:** IBKR said no (margin, permission or price). In a paper
  account this usually means a paper-account setting, such as trading
  permission for stocks (A4).
- **What to do:** read the reason with
  `sudo -u ti-trader journal-query orders ENGINE_LOG` on the server (from a
  developer checkout, `go run ./cmd/journal-query orders ENGINE_LOG`), fix
  the setting at IBKR, and ask before trying again.

### D9. A commission report never arrived

- **What you will see:** "has waited ... for IBKR's commission report".
- **What it means:** a trade happened at IBKR but cannot be recorded
  without its commission.
- **What to do:** check the trade in IBKR, then reconcile the account
  before starting again.

### D10. A report the program cannot state exactly

- **What you will see:** a stop mentioning part shares, a zero or odd
  price, or a commission in another currency.
- **What it means:** the program stops rather than record an approximation.
- **What to do:** treat it as a fault to investigate. Check the order in
  IBKR and do not start again until it is understood.

### D11. The account is Degraded or Halted

- **What you will see:** the dashboard or an alert says Degraded or Halted.
- **What it means:** the risk gate or the morning reconciliation moved the
  account out of Normal.
- **What to do:** `docs/runbooks/halted-account.md` and
  `docs/runbooks/reconciliation.md`.

### D12. The engine refuses to start

- **What you will see:** `sudo systemctl start ti-engine@boost` fails, and
  `journalctl -u ti-engine@boost -n 20` shows the reason. Nothing was
  decided or sent.
- **What it means and what to do**, by the reason it gives:
  - **An unstamped build** ("refuses an unstamped build"): the binary was
    built without its version. Build it again from a clean checkout with
    `deploy/build-engine.sh` (or `make engine` on the Mac) and install it
    (`docs/runbooks/lightsail-deployment.md`).
  - **The mode does not match**: `TI_MODE` in `engines/boost.env` is not
    the `"mode"` in `engines/boost.config` (A5). Make both say `paper`. If
    you change the configuration, that is a new run.
  - **No `run.env`**: systemd cannot load
    `/var/lib/trend-investing/engines/boost/run.env`. Create it from
    `deploy/etc/engines/run.env.example` (B4), with `TI_RUN`, `TI_AS_OF` and
    `TI_RESTART_ARGS=-approval <the approval of B4 step 5>`.
  - **A first paper run without its starting book** ("decides nothing until
    the owner's approval states the starting book"): write Boost's first
    approval with [`operator approve -first-run`](../manual/operator.md#an-accounts-first-run)
    as B4 step 5 says and give it with `-approval`.
  - **A first run's approval after an earlier run** ("is a first run's,
    but ... holds an earlier run"): the dry run's logs are in the folder,
    so the paper run is a fresh run. Step 6 already changed `run.env` to
    the refused name. Confirm no log was created for it. Check the earlier
    log named in the engine's refusal against step 4's `$latest.log` and
    `sudo ls -1A /var/lib/trend-investing/engines/boost/`. If you lost the
    shell, set `latest` to that verified earlier name without `.log`.
    Stop if the names disagree or you cannot identify the last dry run.
    Keep the refused approval. Repeat B4 from step 5 with a new `next`
    (an unused approval path), checking the book in IBKR again.
  - **A repeated start** (the `TI_AS_OF` and configuration an earlier log in
    the folder already opens with): pick a new `TI_AS_OF`, or, if the latest
    log holds nothing past its configuration, resume that log instead
    (`docs/runbooks/durable-log.md`, "Restarting an engine").
  - **Any other reason** (a paper configuration naming an account not
    beginning `DU`, a fresh run without your approval, a resume naming a log
    that is not the latest): `docs/manual/engine.md` and
    `docs/manual/restart.md` list each one and what it needs.

### D13. The data job's warm-up fails

- **What you will see:** the warm-up command (`docs/manual/market-data.md`,
  "The one-time warm-up") prints `ti-data refused:` and a reason, and exits
  1. No file is written, so the engine reads nothing half-made, and every
  recording already fetched is kept: running the same command again fetches
  only what is missing.
- **What to do**, by the reason it gives: an empty `MASSIVE_API_KEY=` line
  (A6); a date that is not the configuration's `warm_up_start` (use that
  date exactly); a history shorter than the indicators need (set an earlier
  `warm_up_start`), or a `warm_up_start` outside Massive's two-year window
  whose sessions, splits and dividends are not all recorded already (set a
  later one), either in your paper configuration, A5: a new configuration, so
  a new run; a closure you recorded that is over two years old, if Massive
  refuses to answer for it (do not remove the closure: get help); the engine not started yet, or its log not readable (start the
  engine once first, B4). The full list is "What can go wrong" in
  `docs/manual/market-data.md`. Do not start paper trading until the warm-up
  has written the run's first file.

### D14. The dry-run month is not done yet

- **What you will see:** nothing stops you: the program does not check the
  plan's gates.
- **What it means:** this runbook starts the plan's Phase 4 (IBKR paper
  trading). Phase 3's gate comes first: a clean dry-run month for Boost on
  Lightsail (`docs/live-trading/plan.md` section 9).
- **What to do:** finish that month before the first paper order. The
  **[NOW]** steps in part A that only set up IBKR can be done earlier.

### D15. A session withheld after the close

- **What you will see:** an urgent page, "decision withheld
  (stale-account-snapshot)", adding "The adapter's reading after the close
  could not stand for the close (broker snapshot ...)" and a reason. In the
  engine's journal the session's `strategy.targets.decided` is `withheld`,
  and the broker snapshot before it has `as_of_close: false` and the reason
  in `not_as_of_close`.
- **What it means:** the adapter's one reading after the close could not
  stand for the account as of the close (your decision of 2026-10-18), so it
  was stamped at its read time and the engine decided nothing for that
  session. The reasons: IBKR showed an order still working for the account
  (from any client), IBKR reported an execution in the account since the
  close, a holding had no official close in the day's file, IBKR's own net
  liquidation was not above zero, the holdings were not the previous
  close's plus or minus the fills since (a trade IBKR did not show the
  adapter, a transfer, a split; the previous close may be the last run's,
  or the starting book you approved the run with), the cash moved by
  more than 1% of net liquidation beyond those fills, the reading was on
  a later date than the close without the Flex reader's executions proof
  (none by 9:00, one set aside, a statement that does not reach midnight,
  or an execution after the close in it), or after the next open,
  or the engine already held a snapshot stamped at or after that close.
  Nothing was ordered; the target in force is unchanged.
- **What to do:** check the account in IBKR for the order, trade, holding
  or cash the reason names. Holdings the run's fills do not explain also
  reach the engine in that day's reconciliation, which takes the account
  out of Normal: settle them as `docs/runbooks/reconciliation.md` says. A trade you placed by hand is reported again at the next
  start's reconciliation; settle it as `docs/runbooks/reconciliation.md`
  says. Otherwise nothing: the next session whose reading passes decides as
  usual. Keep the adapter running, and the Flex reader's Trade Confirmation
  query set up, so the next morning's reading has its executions proof
  (`docs/manual/reconciliation.md`, "The executions proof").
- **A start or reconnect read that stays incomplete no longer stops the
  adapter when no order is due.** If IBKR gives no positions or cash at a
  start or reconnect, the adapter now waits and reads again (1, 5 and 15
  minutes, then every 30) instead of stopping after three tries, so no
  restart is needed for it, and so no restart in the window above. The
  reporter pages once after 60 minutes (`<account>: waiting for a complete
  IBKR reading since <time>`), and at once in one page naming the deliveries
  waiting behind the read. The delivery goes once a read is complete and matched; a
  session whose file is not delivered by the next open is still withheld
  as above ([IBKR adapter](../manual/ibkr-adapter.md), "A reading of
  positions or cash that stays incomplete"; ADR 0025, amended 2026-12-14).
- **A restart after a later close no longer withholds that later session
  too.** An adapter or a fresh run started once a session has closed, with
  the previous session's file still undelivered, holds that batch until the
  later session's own file arrives (the adapter logs `... held: ... waits
  for session <day> closes file ...` once), then sends both as one batch as
  of the newest close ([IBKR adapter](../manual/ibkr-adapter.md), "A batch
  held for a later session's file"). The hold saves the later session only:
  the held session itself is still not decided, and a start during market
  hours (after the next open, before its close) with a file undelivered is
  not held and still withholds that file's session as before. So keep
  restarts and fresh runs out of market hours while a file is undelivered
  ([server](../manual/server.md)). A held batch makes the same-day probe
  fail, naming the session it waits for; that is expected until the file
  arrives. The hold lasts at most until the next NYSE open after the later
  session's close (9:30 New York on the next NYSE day, after any weekend or
  holiday). During the hold the reporter's `no engine heartbeat` does not
  page (on a resumed run each start and reconnect reconciliation is still
  written to the engine's log): check that the later session's file was
  written when the adapter's log shows a hold. If it has not come by that
  open (on the adapter's clock), the adapter reads the batch and stamps it
  at its read time, logging `... released from its hold: session <day>
  closes file had not come by the next open ...` once when this process held
  it (a restart after that open logs no such line), the engine withholds, and this page ("decision
  withheld", `stale-account-snapshot`) comes for the held session.

## The rules and their sources

- AGENTS.md rule 5: no live-order behaviour before the paper-trading and
  limited-live gates.
- ADR 0025 point 3 and point 5: a paper configuration names a paper account;
  on every start and reconnect IBKR's orders, trades and balances are
  matched before any order is accepted, and IBKR's positions and cash are
  sent for the engine to reconcile.
- ADR 0019, ADR 0025 point 5 and ADR 0026 point 1, amended 2026-10-18 (your
  decision): one reading after the close, with nothing working at IBKR and
  no execution since, and holdings and cash the previous close's adjusted
  by the run's fills, is the account as of that close, valued at the
  close; the mark is the official close, and the price band compares
  IBKR's last price with the reference price when IBKR gives one. Point 4, amended: IBKR's `ibapi` is
  pinned by checksum, fetched and verified, never committed. Point 6: IB
  Gateway runs under IBC, credentials only on the server.
- ADR 0027 and `docs/manual/redelivery.md`: journal before send, each order
  sent once.
- ADR 0022 and ADR 0026 points 2, 3 and 8: what IBKR's reports become, the
  whole-share DAY limit order, the hard limits, one client ID per engine.
- `docs/live-trading/plan.md` section 9, Phase 4: IBKR paper trading.

## Related tickets

- #330: the owner's paper account (opened).
- #397: live slice 5, paper sending; its second half (enabling the real
  client, installing `ibapi`, the first order against IBKR's paper gateway,
  the Gateway and API pairing) is what **[AFTER SECOND HALF]** waits for.
- PR #467: the first half (paper sender, `provision.sh twsapi`, the manual
  chapter), merged to `main` as d40b78b.
