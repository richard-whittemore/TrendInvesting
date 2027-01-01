#!/bin/bash
# shellcheck disable=SC2154  # probe, unlocked and the helpers come from inside-systemd.sh, which sources this
# Sourced by inside-systemd.sh once the secrets are unlocked (it uses that
# script's fail, pass, note, with_pass, unlocked, probe and reports). It
# runs the commands of docs/runbooks/first-dry-run-day.md and the paper
# transition of first-paper-order.md B4 as written, in the systemd container,
# against stand-ins: a synthetic Massive on loopback (massive-standin.py),
# the adapter's scripted fake gateway in place of ibapi and IB Gateway
# (gateway-adapter.py), and a clock moved to the
# evening of the start. The engine, the data job, the reporter, the dashboard
# and the adapter's own code are the built ones, run by their installed
# units. Nothing here is a real price, key or account.

doc=/first-dry-run-day.md
test -f "$doc" || fail "the runbook is not in the container at $doc"

# block KIND NAME: the fenced block after the marker "<!-- KIND: NAME -->".
block() {
  local source=$doc
  case $2 in
    paper-*) source=/first-paper-order.md ;;
    engine-account) source=/operator.md ;;
  esac
  # A fenced block inside a numbered list has the marker's indentation.
  awk -v marker="<!-- $1: $2 -->" '
    !want { indent = match($0, /[^ ]/)-1; if (substr($0, indent+1) == marker) want = 1; next }
    { $0 = substr($0, indent+1) }
    /^```/ { if (inside) exit; inside = 1; next }
    inside { print }' "$source"
}

# The owner: an ordinary login on the server, not root and not in
# ti-trader's group, with sudo as the Lightsail image gives its login. Every
# block of the runbook runs as this user, so a command that needs sudo and
# does not say so fails here as it would for the owner.
useradd --create-home --shell /bin/bash owner
printf 'owner ALL=(ALL) NOPASSWD:ALL\n' >/etc/sudoers.d/owner
chmod 0440 /etc/sudoers.d/owner

# run_block COMMANDS: runs them as the owner in a shell of their own WITHOUT
# errexit, as the owner's pasted login shell is: a block stops at a failing
# command only if it stops itself (its own "( set -euo pipefail" wrapper).
# The exit status is that of the block's last command.
run_block() {
  (cd / && runuser -u owner -- bash -c "$1")
}

# The runner's own checks, before it is trusted with the runbook: it has no
# errexit of its own (a bare failing command stops nothing, as in a pasted
# login shell), a block wrapped as the runbook's are does stop, the owner is
# unprivileged, and a ti-trader-only path is refused without sudo and read
# with it.
selftest=$(run_block 'false; echo after-the-failure' 2>&1) || true
grep -q after-the-failure <<<"$selftest" || fail "run_block stops a block at a failing command: the rehearsal would hide a block that does not stop itself"
status=0
selftest=$(run_block '( set -euo pipefail; false; echo after-the-failure ); echo shell-still-open' 2>&1) || status=$?
! grep -q after-the-failure <<<"$selftest" || fail "a wrapped block ran a command after a failing one"
grep -q shell-still-open <<<"$selftest" || fail "a wrapped block ended the owner's shell"
status=0
run_block '( set -euo pipefail; false; echo after-the-failure )' >/dev/null 2>&1 || status=$?
test "$status" != 0 || fail "a wrapped block that failed exited 0"
test "$(run_block 'id -un')" = owner || fail "the runbook's blocks do not run as the owner"
install -d -o ti-trader -g ti-trader -m 0750 /var/lib/trend-investing/engines/selftest
status=0
run_block 'ls /var/lib/trend-investing/engines/selftest' >/dev/null 2>&1 || status=$?
test "$status" != 0 || fail "the owner can list a ti-trader-only directory without sudo"
run_block 'sudo ls /var/lib/trend-investing/engines/selftest' >/dev/null || fail "the owner cannot list it with sudo"
rmdir /var/lib/trend-investing/engines/selftest

# remap_expr: a sed program applied to a block and its expected lines, for
# the drill at the end, which runs the recovery section's commands for a
# halted run of another name.
remap_expr='s/^$//'
remap() { sed -e "$remap_expr"; }

# step NAME [STATUS [EXPECT [EXAMPLE]]]: runs the runbook's NAME block as the owner,
# as written, and requires every line of the expected block (EXPECT, else
# NAME), in order, to appear in the output: a line as a whole, or, marked
# "~ ", as a pattern. Each match consumes the output through the line it
# matched. EXAMPLE remaps only the expected lines. The output is kept in $out.
out=
withvars=
step() {
  local cmds want line status=0 rest found newrest o pat mode
  cmds=$(block rehearsed "$1" | remap)
  test -n "$cmds" || fail "the runbook has no command block 'rehearsed: $1'"
  # B4's owner checks the book after setting the dates. Only the fake
  # Gateway has these holdings and cash (gateway-adapter.py).
  if test "$1" = paper-approve; then
    cmds="$(block rehearsed engine-account)
latest=$predecessor
cash=100000.00
positions=none
$cmds"
  fi
  # The run names are set once in the owner's shell and read by
  # its later blocks; each block here is a shell of its own, so they are set
  # again in front of it.
  if test -n "$withvars"; then cmds=$(block rehearsed "$withvars" | remap)$'\n'$cmds; fi
  want=$(block expect "${3:-$1}" | sed -e "${4:-$remap_expr}")
  test -n "$want" || fail "the runbook has no expected output block 'expect: ${3:-$1}'"
  out=$(run_block "$cmds" 2>&1) || status=$?
  printf 'REHEARSAL step %s output:\n%s\n' "$1" "$out" | sed 's/^/    /'
  if test "$status" != "${2:-0}"; then fail "step $1 exited $status, want ${2:-0}"; fi
  rest=$out
  while IFS= read -r line; do
    test -n "$line" || continue
    mode=lit
    pat=$line
    if [[ $line == "~ "* ]]; then
      mode=re
      pat=${line:2}
    fi
    found=
    newrest=
    while IFS= read -r o || test -n "$o"; do
      if test -z "$found"; then
        if test "$mode" = re; then
          if [[ $o =~ $pat ]]; then found=1; fi
        elif test "$o" = "$pat"; then
          found=1
        fi
        continue
      fi
      newrest+=$o$'\n'
    done <<<"$rest"
    test -n "$found" || fail "step $1: the runbook promises '$pat', which the output lacks (or has out of order)"
    rest=$newrest
  done <<<"$want"
}

# --- Stand-ins for what provision.sh and the owner already did.
useradd --system --gid ti-trader --no-create-home --shell /usr/sbin/nologin ti-operator
for d in data engines flex adapters; do install -d -o ti-trader -g ti-trader -m 0750 /var/lib/trend-investing/$d; done
install -d -o ti-trader -g ti-trader -m 0750 /var/lib/trend-investing/engines/boost /var/lib/trend-investing/adapters/boost /var/lib/trend-investing/flex/boost
install -d -o ti-operator -g ti-trader -m 0750 /var/lib/trend-investing/engines/boost/operator
install -D -m 0755 /dev/null /usr/local/libexec/trend-investing/clock-check.sh
printf '#!/bin/sh\nexit 0\n' >/usr/local/libexec/trend-investing/clock-check.sh
for b in ti-data ti-reporter ti-dashboard operator journal-query; do
  case $b in
    operator | journal-query) install -D -m 0755 "/dist/$b" "/opt/trend-investing/bin/$b" && ln -sfn "/opt/trend-investing/bin/$b" "/usr/local/bin/$b" ;;
    *) install -D -m 0755 "/dist/$b" "/opt/trend-investing/bin/$b" ;;
  esac
done
cp /deploy/systemd/ti-dashboard.service /deploy/systemd/ti-data.timer /deploy/systemd/ti-reporter@.timer /etc/systemd/system/
cp /deploy/systemd/ti-engine@.service /etc/systemd/system/
rm -rf /etc/systemd/system/ti-engine@.service.d
systemctl reset-failed || true

# ibapi is not installed here: provision.sh twsapi's record is written as it
# writes it, and gateway-adapter.py stands in for the adapter environment's
# python3 (the real adapter code, the fake gateway).
# shellcheck source=/dev/null
. /deploy/versions.env
artefact=installer
pinned_sha=$TWSAPI_SHA256
if test "$(uname -m)" != x86_64; then
  artefact=archive
  pinned_sha=$TWSAPI_ARCHIVE_SHA256
fi
printf 'TWSAPI_VERSION=%s\nTWSAPI_SHA256=%s\nTWSAPI_ARTEFACT=%s\nPROTOBUF_VERSION=%s\nPROTOBUF_SHA256=%s\n' \
  "$TWSAPI_VERSION" "$pinned_sha" "$artefact" "$PROTOBUF_VERSION" "$PROTOBUF_SHA256" >/opt/trend-investing/twsapi/INSTALLED
rm -f /opt/trend-investing/adapter/adapter/ibkr/cli.py /opt/trend-investing/adapter/adapter/ibkr/flex.py
install -d /opt/rehearsal/tests
install -m 0644 /adapter/ibkr/tests/fake_tws.py /opt/rehearsal/tests/
install -m 0755 /deploy/rehearsal/gateway-adapter.py /opt/rehearsal/gateway-adapter.py
printf '#!/bin/sh\nexec /usr/bin/python3 /opt/rehearsal/gateway-adapter.py "$@"\n' >/opt/trend-investing/adapter-venv/bin/python3
chmod 0755 /opt/trend-investing/adapter-venv/bin/python3
chmod -R go+rX /opt/rehearsal

# The adapter's configuration as provision.sh services creates it: dry-run,
# sending off. Its code is not installed yet, as on a server where
# provision.sh adapter was never run: the runbook's check says so.
test ! -e /opt/trend-investing/adapter/adapter/ibkr/cli.py || fail "the adapter's code is still installed"

# The synthetic Massive: HTTPS on loopback, a throwaway certificate trusted
# through SSL_CERT_FILE, api.massive.com resolved to loopback, and the
# data job's 12.5-second request spacing skipped (its sleeps only; the
# stand-in cannot be rate limited). The job's own command line is unchanged.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=api.massive.com -addext subjectAltName=DNS:api.massive.com \
  -keyout "$probe/massive.key" -out "$probe/massive.crt" 2>/dev/null
chmod 0644 "$probe/massive.crt"
: >"$probe/massive-requests"
chmod 0644 "$probe/massive-requests"
echo '127.0.0.1 api.massive.com' >>/etc/hosts
systemd-run --quiet --unit=ti-probe-massive python3 /deploy/rehearsal/massive-standin.py "$probe/massive.crt" "$probe/massive.key" "$probe/massive-requests"
install -d /opt/rehearsal/site
# The clock: every Python program started from now on (the data job, the
# adapter) reads datetime.now() shifted by the number of seconds in
# TI_REHEARSAL_CLOCK_OFFSET, which clock_at sets for the units about to be
# started. The data job's request spacing is skipped too.
cat >/opt/rehearsal/site/sitecustomize.py <<'PYSITE'
import datetime
import os
import sys
import time

_real = datetime.datetime
_offset = datetime.timedelta(seconds=int(os.environ.get("TI_REHEARSAL_CLOCK_OFFSET", "0")))


class _Shifted(_real):
    @classmethod
    def now(cls, tz=None):
        return _real.now(tz) + _offset


datetime.datetime = _Shifted
if os.path.basename(sys.argv[0]) == "ti-data":
    time.sleep = lambda seconds: None
PYSITE
chmod -R go+rX /opt/rehearsal
systemctl set-environment "PYTHONPATH=/opt/rehearsal/site" "SSL_CERT_FILE=$probe/massive.crt"
# clock_at "DATE TIME" (New York): the clock the units started from now on
# see, ticking from there.
clock_at() {
  local target now
  target=$(TZ=America/New_York date -d "$1" +%s)
  now=$(date +%s)
  systemctl set-environment "TI_REHEARSAL_CLOCK_OFFSET=$((target - now))"
}
clock_at "2026-10-24 19:00"

# IB Gateway's stand-in: a unit of the Gateway's name that listens on its
# port (the adapter's connection itself is the scripted fake).
cat >/etc/systemd/system/ti-gateway.service <<UNIT
[Unit]
Description=Stand-in IB Gateway (rehearsal): listens on 4002
[Service]
Type=simple
ExecStart=/usr/bin/python3 /deploy/rehearsal/listen.py
UNIT
systemctl daemon-reload
systemctl start ti-gateway.service || { journalctl -u ti-gateway --no-pager -o cat | tail -n 8 >&2; fail "the stand-in Gateway did not start"; }

# The secrets as the owner has them by now: the Massive key (synthetic) and
# the Boost account (invented, as fake_tws.py's).
cat >/root/ti-editor.sh <<'ED'
#!/bin/sh
cat /dev/shm/ti-edit/content >"$1"
ED
chmod 0755 /root/ti-editor.sh
install -d -m 0700 /dev/shm/ti-edit
{ cat "$unlocked/secrets.env"; printf 'MASSIVE_API_KEY=synthetic-key-0123456789\n'; } >/dev/shm/ti-edit/content
EDITOR=/root/ti-editor.sh with_pass ti-secrets edit secrets.env >/dev/null || fail "ti-secrets edit secrets.env failed"
printf 'IBKR_ACCOUNT_BOOST=DUX1234567\n' >/dev/shm/ti-edit/content
EDITOR=/root/ti-editor.sh with_pass ti-secrets edit accounts/boost.env >/dev/null || fail "ti-secrets edit accounts/boost.env failed"

# --- Step 0: where the server stands. The adapter's code is the one thing
# the owner may need to install; do what the runbook says for it.
systemctl stop ti-data.timer ti-reporter@boost.timer 2>/dev/null || true
out=$(run_block "$(block rehearsed preflight)" 2>&1) || true
if grep -qxF 'adapter-code-installed' <<<"$out"; then fail "the adapter's code was reported installed before provision.sh adapter ran"; fi
grep -qF 'STOP: adapter code missing: run sudo deploy/provision.sh adapter' <<<"$out" || fail "the preflight did not stop with its message when the adapter's code is missing: $out"
if grep -qxF 'inactive' <<<"$out"; then fail "the preflight went on to stop the timers after a failed check"; fi
TI_REHEARSAL_ANY_ARCH=1 /deploy/provision.sh adapter >/dev/null || fail "provision.sh adapter failed"
test -f /opt/trend-investing/adapter/adapter/ibkr/cli.py || fail "provision.sh adapter did not install the adapter's code"
step preflight
pass "step 0: the preflight reports the server as the owner described it, and the adapter's code is installed by provision.sh adapter"

# Only this empty state permits B4's never-run exception (ADR 0027).
out=$(run_block "$(block rehearsed paper-stop)" 2>&1) || fail "B4 failed before the first run: $out"
grep -qF 'No earlier log' <<<"$out" || fail "B4 did not identify the never-run account"

# --- Steps 1 to 4: the account in the configuration, the first run's
# approval, the run file, then the engine, started by its own unit.
# A placeholder that has the shape but no digit (DUXXXXXXX) is not an account
# number: the step stops before it touches the configuration.
printf 'IBKR_ACCOUNT_BOOST=DUXXXXXXX\n' >/dev/shm/ti-edit/content
EDITOR=/root/ti-editor.sh with_pass ti-secrets edit accounts/boost.env >/dev/null || fail "ti-secrets edit accounts/boost.env failed"
step account 1 account-invalid
grep -q '"account_id": "joint"' /etc/trend-investing/engines/boost.config || fail "the account step changed the configuration for a placeholder"
printf 'IBKR_ACCOUNT_BOOST=DUX1234567\n' >/dev/shm/ti-edit/content
EDITOR=/root/ti-editor.sh with_pass ti-secrets edit accounts/boost.env >/dev/null || fail "ti-secrets edit accounts/boost.env failed"
step account
# Run again it changes nothing and says the same; a configuration that
# already names another account stops the step before it changes anything.
step account
config=/etc/trend-investing/engines/boost.config
sed -i 's/"account_id": "DUX1234567"/"account_id": "DUX1234569"/' "$config"
step account 1 account-refused
grep -q '"account_id": "DUX1234569"' "$config" || fail "the account step changed a configuration that names another account"
sed -i 's/"account_id": "DUX1234569"/"account_id": "DUX1234567"/' "$config"
step approve
test -s /var/lib/trend-investing/engines/boost/first-run-approval.json || fail "operator approve wrote no approval"
step run-env
test "$(stat -c %U:%G /var/lib/trend-investing/engines/boost/run.env)" = ti-trader:ti-trader || fail "run.env is not the engine user's"
step engine
rm -rf /dev/shm/ti-edit
pass "steps 1 to 4: the account is named in the configuration, the first run is approved with its starting book, run.env is written and the real engine unit starts the dry-run engine"

# The warm-up command as market-data.md gave it before (the plain-text path)
# is refused: the file is not there, only its encrypted copy.
status=0
systemd-run --wait --collect -p User=ti-trader -p Group=ti-trader -p LoadCredential=secrets:/etc/trend-investing/secrets.env \
  /bin/true >/dev/null 2>&1 || status=$?
test "$status" != 0 || fail "a credential loaded from the plain-text /etc/trend-investing/secrets.env, which must not exist"
test ! -e /etc/trend-investing/secrets.env || fail "secrets.env is in plain text"

# --- Step 3: the one-time warm-up, with the encrypted secrets, against the
# synthetic Massive on the Saturday evening's clock.
# The wait has a deadline. A warm-up that never ends (a stand-in for it: a
# unit of its name that sleeps) is given up on after the deadline, which the
# rehearsal shortens to six seconds, with the message the runbook promises.
engines=/var/lib/trend-investing/engines/boost
systemd-run --quiet --unit=ti-warmup --collect /bin/sleep 300
remap_expr='s/10800/6/;s/sleep 30/sleep 1/'
step warmup-wait 1 warmup-late
! grep -q 'Deactivated successfully' <<<"$out" || fail "the late warm-up was reported as finished"
remap_expr='s/^$//'
systemctl stop ti-warmup.service
step warmup
# A warm-up that does not end is given up on here too, after fifteen
# minutes, not the runbook's three hours.
remap_expr='s/10800/900/;s/sleep 30/sleep 1/'
step warmup-wait
remap_expr='s/^$//'
test -s /var/lib/trend-investing/data/streams/boost/run-2026-10-24/boost-2026-10-23.jsonl || fail "the warm-up wrote no stream file"
fetched=$(grep -c '^/v2/aggs/grouped/' "$probe/massive-requests")
test "$fetched" -gt 440 || fail "the warm-up fetched only $fetched sessions"
pass "step 3: the warm-up command, run with the encrypted secrets unlocked, records $fetched sessions from the stand-in Massive and writes the run's first file"

# --- Step 6: the adapter, dry-run, started by its own unit; it reads the
# account from the fake gateway and delivers the warm-up.
step adapter
pass "step 6: the adapter unit starts in dry-run with sending off, reconciles against the approved book, and delivers the warm-up; the engine stays out of Halted"

# Readiness counts only this start's acknowledgements. The adapter is
# restarted on a run.env whose log does not exist, so the new invocation
# refuses to start; the journal still holds the first invocation's
# acknowledgement of the session, which must not make it ready.
systemctl stop ti-adapter-boost.service
cp -p "$engines/run.env" /root/run.env.keep
sed -i 's/^TI_RUN=.*/TI_RUN=run-no-such-log/' "$engines/run.env"
remap_expr='s/seq 60/seq 2/;s/sleep 5/sleep 1/'
step adapter 1 adapter-not-ready
remap_expr='s/^$//'
! grep -q 'market.session.closed' <<<"$out" || fail "the readiness check showed an earlier start's acknowledgement"
cp -p /root/run.env.keep "$engines/run.env"
systemctl reset-failed ti-adapter-boost.service || true
systemctl start ti-adapter-boost.service
for _ in $(seq 30); do systemctl is-active --quiet ti-adapter-boost && break; sleep 1; done
sleep 20 # the failed start's page, if it pages, is sent before the weekend's firings are counted
pass "step 6: an earlier start's acknowledgement does not make a start that never connected ready"

# --- Step 7: the two timers, and what the weekend's firings do. A page is
# a POST to Pushover's endpoint, so none may be added by any firing here.
grouped() { grep -c '^/v2/aggs/grouped/' "$probe/massive-requests" || true; }
before_requests=$(grouped)
before_pages=$(pushover_pages)
step timers
test "$(grouped)" = "$before_requests" || fail "Saturday's firings fetched a session although Friday's file was written"
test "$(pushover_pages)" = "$before_pages" || fail "a Saturday firing paged"
pass "step 7: both timers start, and the Saturday firings succeed, fetch no session and page nothing"

# Sunday 09:05 (after the Gateway's cold login): the same, again.
clock_at "2026-10-25 09:05"
# Only the data job: it is Python, and the clock above moves what it reads.
# The reporter is a Go program with no clock to move, so it cannot be made
# to see a Sunday here; its weekend firings are not rehearsed (step 7 above
# ran it once, on the container's own clock).
systemctl start ti-data.service
test "$(systemctl show -p Result --value ti-data.service)" = success || fail "ti-data.service did not succeed on Sunday"
test "$(grouped)" = "$before_requests" || fail "Sunday's data job fetched a session"
test "$(pushover_pages)" = "$before_pages" || fail "a Sunday firing paged"
pass "Sunday's firing of the data job succeeds quietly: nothing to record, no page"

# Tuesday 07:06: the data job's morning firing writes Monday's file (the free
# plan serves a session the next morning). The adapter is stopped first:
# Monday's file is delivered behind its morning reading, below.
systemctl stop ti-adapter-boost.service
clock_at "2026-10-27 07:06"
systemctl start ti-data.service
test "$(systemctl show -p Result --value ti-data.service)" = success || fail "Monday's data job did not succeed: $(journalctl -u ti-data.service --no-pager -o cat | tail -n 3)"
monday=/var/lib/trend-investing/data/streams/boost/run-2026-10-24/boost-2026-10-26.jsonl
test -s "$monday" || fail "Monday's firing wrote no file for 2026-10-26"
grep -qxF "$monday" <<<"$(journalctl -u ti-data.service --no-pager -o cat | grep '^/var/lib' | tail -n 1)" || fail "Monday's firing did not print the file it wrote"
test "$(grouped)" -gt "$before_requests" || fail "Monday's firing fetched no session"
test "$(pushover_pages)" = "$before_pages" || fail "Monday's firing paged"
pass "Tuesday's 07:06 firing of the data job writes boost-2026-10-26.jsonl beside Friday's, and pages nothing"

# Tuesday 07:10: the morning delivery of Monday's session (ADR 0019, amended
# 2026-10-27). The reading is on a later New York date than the close, so it
# stands for Monday's close only with the Flex reader's executions proof. A
# stand-in for the reader's 05:30 reading writes it as flex.py writes one: a
# Trade Confirmation statement ending Tuesday, asked for at 05:30, listing
# no execution. Without it the adapter waits (until 09:00); with it, the
# real adapter delivers Monday's file behind one reading stamped as of
# Monday's close, and the engine decides the session.
clock_at "2026-10-27 07:10"
flexdir=/var/lib/trend-investing/flex/boost
rm -f "$flexdir/executions.json"
systemctl start ti-adapter-boost.service
invocation=$(systemctl show -p InvocationID --value ti-adapter-boost)
for _ in $(seq 60); do
  journalctl _SYSTEMD_INVOCATION_ID="$invocation" --no-pager -o cat | grep -q 'waits for the Flex reader' && break
  sleep 1
done
journalctl _SYSTEMD_INVOCATION_ID="$invocation" --no-pager -o cat | grep -q 'waits for the Flex reader' || fail "the morning delivery did not wait for the executions proof: $(journalctl -u ti-adapter-boost -n 8 --no-pager -o cat)"
! grep -q 'session-closed:2026-10-26' "$engines/run-2026-10-24.log" || fail "Monday's session was delivered before its executions proof"
printf '%s\n' '{"account_id":"DUX1234567","checked_at":"2026-10-27T09:30:00Z","covered_until":"2026-10-27T04:00:00Z","executions":[],"fetched_at":"2026-10-27T09:30:00Z","from_date":"20261021","query":"trades","section":"TradeConfirms","state":"read","to_date":"20261027"}' >"$flexdir/executions.json"
chown ti-trader:ti-trader "$flexdir/executions.json"
chmod 0640 "$flexdir/executions.json"
for _ in $(seq 120); do grep -q 'session-closed:2026-10-26' "$engines/run-2026-10-24.log" && break; sleep 1; done
grep -q 'session-closed:2026-10-26' "$engines/run-2026-10-24.log" || fail "the morning delivery of Monday's file did not reach the engine: $(journalctl -u ti-adapter-boost -n 8 --no-pager -o cat)"
grep '"type":"account.broker.snapshot"' "$engines/run-2026-10-24.log" | grep '"as_of":"2026-10-26T20:00:00Z"' | grep -q '"as_of_close":true' || fail "Monday's morning reading was not stamped as of Monday's close: $(grep '"type":"account.broker.snapshot"' "$engines/run-2026-10-24.log" | tail -n 1 | grep -o '"not_as_of_close":"[^"]*"')"
systemctl stop ti-adapter-boost.service
pass "Tuesday 07:10: the adapter waits for the Flex reader's executions proof, then delivers Monday's file behind a morning reading stamped as of Monday's close"
clock_at "2026-10-24 19:00"

# --- Step 8: the dashboard, on loopback.
step dashboard
# The card's data job line is read inside the unit's own sandbox
# (ProtectSystem=strict, user ti-trader, no journal group): Monday's run
# succeeded, so anything but that success, an unknown above all, means the
# unit cannot ask systemd; the sessions are not shown, by design
# (docs/manual/alerts-and-dashboard.md, "The data job's line"). One grep on
# the Boost line's whole text, so another account's line cannot satisfy it.
dash_job=$(curl -s --max-time 40 http://127.0.0.1:8088/api/summary.json)
if ! grep -qE 'Data job \(ti-data\.service\): last run ended [0-9-]+ [0-9:]+Z, succeeded; the sessions it recorded are not shown here \(the daily summary has them\)' <<<"$dash_job"; then
  fail "the dashboard does not show Monday's data job run as a success: $(grep -o 'Data job ([^"]*' <<<"$dash_job")"
fi
pass "step 8: the dashboard unit starts on loopback and answers read-only, and shows the data job's last run, read from systemd inside its sandbox"

# --- If the engine halts on its first reading. A drill of the owner's case:
# the FIRST run (no earlier log, a -first-run approval, TI_AS_OF 20:00) halts
# on a book that is not the account's, then the section is followed with its
# own names (halted, next, asof), on the run name the section does not use:
# 2026-10-25 in place of 2026-10-24, so the new run is run-2026-10-25b and
# its start, 19:59, is one minute EARLIER than the halted run's. The earlier
# real run's files are set aside so that the halted run has no predecessor,
# as on the server.
systemctl stop ti-adapter-boost.service ti-engine@boost.service ti-data.timer ti-reporter@boost.timer
aside=/root/aside-run-2026-10-24
install -d "$aside"
mv "$engines"/run-2026-10-24.* "$aside"/
test -z "$(ls "$engines"/*.log 2>/dev/null)" || fail "the drill's halted run still has an earlier log"
runuser -u ti-trader -- operator approve -first-run -state-dir "$engines" -account DUX1234567 -by owner \
  -positions "" -cash 90000.00 -currency USD -out "$engines/first-run-approval-run-2026-10-25.json" >/dev/null || fail "the drill's wrong-book approval was refused"
printf 'TI_RUN=run-2026-10-25\nTI_AS_OF=2026-10-26T20:00:00Z\nTI_RESTART_ARGS=-approval %s/first-run-approval-run-2026-10-25.json\n' "$engines" >"$engines/run.env"
chown ti-trader:ti-trader "$engines/run.env"
systemctl start ti-engine@boost.service
for _ in $(seq 30); do systemctl is-active --quiet ti-engine@boost && test -s "$engines/run-2026-10-25.log" && break; sleep 1; done
test -s "$engines/run-2026-10-25.log" || fail "the drill's engine did not start: $(journalctl -u ti-engine@boost -n 5 --no-pager -o cat)"
# Bounded: systemd stops the warm-up after fifteen minutes and --wait then
# returns non-zero, which fails the rehearsal.
systemd-run --quiet --wait --collect --unit=ti-warmup-drill -p RuntimeMaxSec=900 -p User=ti-trader -p Group=ti-trader \
  -p LoadCredential=secrets:/run/trend-investing/secrets/units/data.env \
  /opt/trend-investing/bin/ti-data --data /var/lib/trend-investing/data --config /etc/trend-investing/engines/boost.config \
  --engine-log "$engines/run-2026-10-25.log" --backfill-from 2025-01-02 || fail "the drill's warm-up failed or ran past its 15-minute limit"
systemctl start ti-adapter-boost.service
for _ in $(seq 120); do grep -q '"state":"halted"' "$engines/run-2026-10-25.log" && break; sleep 1; done
grep -q '"state":"halted"' "$engines/run-2026-10-25.log" || fail "the engine did not halt on a first reading that is not the approved book: $(journalctl -u ti-adapter-boost -n 8 --no-pager -o cat)"
note "the drill's first run halted on its first reading, as a mistyped book makes it"
rehearse_capital_safety_in_window

# The recovery section's names (recover-vars) are prefixed to each of its
# blocks, as the owner sets them once; the drill's run names replace the
# section's, so halted is run-2026-10-25 and next run-2026-10-25b. asof
# (19:59) is the section's own.
remap_expr='s/run-2026-10-24/run-2026-10-25/g'
withvars="recover-vars"
step recover-stop
# A mistyped halted name: operator's own error is shown and the block stops
# with the runbook's message, not "it did not halt".
badout=$(run_block "$(block rehearsed recover-vars | remap)"$'\n'"halted=run-2026-10-25B"$'\n'"$(block rehearsed recover-approve | remap)" 2>&1) || true
grep -qF 'STOP: operator could not read run-2026-10-25B.log: check the name in halted' <<<"$badout" || fail "a mistyped halted name did not stop with the runbook's message: $badout"
if grep -qF 'it did not halt' <<<"$badout"; then fail "a mistyped halted name was reported as a run that did not halt"; fi
# The second recovery has its own names block, to paste instead of the first.
second=$(block rehearsed recover-vars-2 | remap)
test -n "$second" || fail "the runbook has no 'rehearsed: recover-vars-2' block"
grep -qx 'halted=run-2026-10-25b' <<<"$second" || fail "the second recovery's names do not start from the first recovery's new run: $second"
step recover-approve
step recover-run-env
step engine 0 engine-again
before_recovery=$(grouped)
step recover-warmup 0 warmup
# The wait is bounded here as in step 5.
remap_expr='s/run-2026-10-24/run-2026-10-25/g;s/10800/900/;s/sleep 30/sleep 1/'
step recover-warmup-wait
remap_expr='s/run-2026-10-24/run-2026-10-25/g'
refetched=$(($(grouped) - before_recovery))
test "$refetched" -lt 5 || fail "the second warm-up fetched $refetched sessions; the runbook says it fetches only the missing days"
step recover-adapter
withvars=
pass "recovery: the first run (as of 20:00) halted on a wrong book; the section's names, the approval clearing its incident, run.env with an as-of one minute earlier, and the engine, warm-up and adapter blocks start a new run that stays out of Halted; the second warm-up fetched $refetched sessions (the days missing from the recordings)"
remap_expr='s/^$//'

# --- The Traditional IRA (the runbook's section "The Traditional IRA"): its
# engine started by its own unit, a stand-in for its warm-up (the container
# has no Massive, sector sources or recordings for the real job, whose
# warm-up command inside.sh rehearses on synthetic recordings), then its
# adapter, ti-adapter@trad-ira, started by the template's own unit with the
# scripted Gateway (client ID 12; account values as ibapi gives them, the
# IRA's settled cash among them; every contract lookup answered), and the
# same-day probe on what that start logged and the engine journalled. The
# account is invented, as Boost's.
install -d -o ti-trader -g ti-trader -m 0750 /var/lib/trend-investing/engines/trad-ira /var/lib/trend-investing/adapters/trad-ira /var/lib/trend-investing/flex/trad-ira
install -d -o ti-operator -g ti-trader -m 0750 /var/lib/trend-investing/engines/trad-ira/operator
install -m 0644 /deploy/etc/engines/trad-ira.env /deploy/etc/engines/trad-ira.config /etc/trend-investing/engines/
install -D -m 0644 /deploy/etc/adapters/trad-ira.json.example /etc/trend-investing/adapters/trad-ira.json
cp /deploy/systemd/ti-adapter@.service /etc/systemd/system/
# The IRA adapter wants its own Gateway (docs/manual/server.md, "The
# Traditional IRA's Gateway"): a stand-in of that instance's name on its port.
# As provision.sh services installs them: the port check and the instance's env.
install -m 0755 /deploy/libexec/check-adapter-port.py /usr/local/libexec/trend-investing/
printf 'GATEWAY_MAJOR=1050\nTI_GATEWAY_RESTART_TIME=11:55 PM\nTI_GATEWAY_COLD_RESTART=09:20\nTI_GATEWAY_API_PORT=4003\nTI_GATEWAY_DISPLAY=100\n' \
  >/etc/trend-investing/gateway-trad-ira.env
cat >/etc/systemd/system/ti-gateway@trad-ira.service <<UNIT
[Unit]
Description=Stand-in IB Gateway for trad-ira (rehearsal): listens on 4003
[Service]
Type=simple
ExecStart=/usr/bin/python3 /deploy/rehearsal/listen.py 4003
UNIT
systemctl daemon-reload
install -d -m 0700 /dev/shm/ti-edit
printf 'IBKR_ACCOUNT_TRAD_IRA=DUX1234568\n' >/dev/shm/ti-edit/content
EDITOR=/root/ti-editor.sh with_pass ti-secrets edit accounts/trad-ira.env >/dev/null || fail "ti-secrets edit accounts/trad-ira.env failed"
rm -rf /dev/shm/ti-edit
step ira-preflight
step ira-account
grep -q '"birth": "1975-06"' /etc/trend-investing/engines/trad-ira.config || fail "the IRA's birth was not named"
step ira-approve
step ira-run-env
step ira-engine
ira_engines=/var/lib/trend-investing/engines/trad-ira
written=$(runuser -u ti-trader -- python3 /deploy/rehearsal/ira-stream.py "$ira_engines/run-ira-2026-10-29.log" \
  /var/lib/trend-investing/data/streams/trad-ira 2025-01-02 2026-10-23) || fail "the stand-in IRA warm-up wrote no stream"
test -s "$written" || fail "the stand-in IRA warm-up wrote no stream"
step ira-adapter
snapshot_version=$(python3 - /etc/trend-investing/engines/trad-ira.config <<'PYTHON'
import json
import sys
with open(sys.argv[1]) as source:
    rule = json.load(source)["execution"]["share_quantity"]
# ADR 0026 D7-F uses version-6 cash snapshots; D7-L is refused at start
# (ADR 0026, "Note (2026-12-23): D7-L is retired"), so no other rule reaches this step.
print({"fractional": 6}[rule])
PYTHON
)
grep '"type":"account.snapshot"' "$ira_engines/run-ira-2026-10-29.log" | grep -q "\"schema_version\":${snapshot_version}[,}]" || fail "the IRA engine journalled no version-$snapshot_version account snapshot"
grep '"type":"market.mark.recorded"' "$ira_engines/run-ira-2026-10-29.log" | grep -q '"con_id":' || fail "the IRA engine journalled no mark with its contract"
if grep -q '"send":true' "$ira_engines/run-ira-2026-10-29.log"; then fail "the IRA's dry-run engine released an order to be sent"; fi
# The documented example shows D7-F, the only rule accepted at start.
remap_expr="s/account snapshot version 6 /account snapshot version $snapshot_version /"
step ira-probe
remap_expr='s/^$//'
# A start whose configuration names another client ID never connects: the
# template hands the adapter the instance's TI_ADAPTER_CLIENT_ID.
systemctl stop ti-adapter@trad-ira.service
sed -i 's/"client_id": 12/"client_id": 11/' /etc/trend-investing/adapters/trad-ira.json
systemctl start ti-adapter@trad-ira.service || true
for _ in $(seq 30); do systemctl is-failed --quiet ti-adapter@trad-ira.service && break; sleep 1; done
systemctl is-failed --quiet ti-adapter@trad-ira.service || fail "the IRA adapter started on a configuration naming Boost's client ID"
# Drain the journal: grep -q can close the pipe early and make journalctl
# fail with SIGPIPE under pipefail even when the expected refusal is present.
journalctl -u ti-adapter@trad-ira.service --no-pager -o cat | grep 'names client_id 11, but the instance.s settings give 12' >/dev/null || fail "the IRA adapter's refusal does not name the two client IDs"
sed -i 's/"client_id": 11/"client_id": 12/' /etc/trend-investing/adapters/trad-ira.json
systemctl reset-failed ti-adapter@trad-ira.service
# The template refuses the boost instance: Boost keeps its own adapter unit.
if systemctl start ti-adapter@boost.service 2>/dev/null; then sleep 2; fi
journalctl -u ti-adapter@boost.service --no-pager -o cat | grep -q 'has its own adapter unit, ti-adapter-boost.service' || fail "ti-adapter@boost was not refused"
systemctl reset-failed ti-adapter@boost.service || true
systemctl stop ti-engine@trad-ira.service
pass "the Traditional IRA: the runbook's blocks name its account and birth, approve its first run, start its engine, start ti-adapter@trad-ira (client ID 12) on its stream, which delivers a version-$snapshot_version snapshot selected by its execution rule and marks with their contracts and sends nothing, and the same-day probe passes; a configuration naming another client ID and the boost instance of the template are refused"

# --- First paper order B4. Finish the recovered dry run's Monday delivery
# with Tuesday's executions proof. Both dry logs stay in the engine folder.
dry=run-2026-10-25b
paper=run-paper-2026-10-27
streams=/var/lib/trend-investing/data/streams/boost
systemctl stop ti-adapter-boost
clock_at "2026-10-27 07:10"
systemctl start ti-data.service
systemctl start ti-adapter-boost
for _ in $(seq 120); do grep -q 'session-closed:2026-10-26' "$engines/$dry.log" && break; sleep 1; done
grep -q 'session-closed:2026-10-26' "$engines/$dry.log" || fail "the recovered dry run did not receive Monday's file"
systemctl start ti-data.timer ti-reporter@boost.timer
clock_at "2026-10-27 08:15"
# Before B4 stops anything, protect both runs' immutable evidence and the
# running log's existing bytes. A clean stop appends a mark and writes the
# end-of-run journal (ADR 0027, "The marker", and docs/runbooks/durable-log.md).
halted=run-2026-10-25
# Each file the two dry runs must keep, named one by one: a glob that still
# matches one file (the first run's approval, Friday's warm-up) would hide
# the loss of another. The globs add any further evidence beside them.
dry_evidence() {
  local path
  for path in "$engines/$halted".{log,journal} "$engines/first-run-approval-$halted.json" \
    "$engines/approval-$dry.json" "$engines/incident-look-$dry.json" "$streams/$halted/boost-2026-10-23.jsonl" \
    "$streams/$dry/boost-2026-10-23.jsonl" "$streams/$dry/boost-2026-10-26.jsonl"; do
    test -s "$path" || { echo "missing dry-run evidence: $path"; return 1; }
    printf '%s\n' "$path"
  done
}
for path in "$engines/approval-$dry.json" "$streams/$dry/boost-2026-10-26.jsonl"; do
  mv "$path" "$probe/set-aside"
  if missing=$(dry_evidence); then
    mv "$probe/set-aside" "$path"
    fail "the dry-run manifest accepted a missing $path"
  fi
  mv "$probe/set-aside" "$path"
  grep -qF "missing dry-run evidence: $path" <<<"$missing" || fail "the dry-run manifest did not name $path: $missing"
done
required=$(dry_evidence) || fail "$required"
mapfile -t required <<<"$required"
sha256sum "${required[@]}" "$engines"/*approval*.json "$streams/$halted"/*.jsonl "$streams/$dry"/*.jsonl >"$probe/dry.sha256"
dry_bytes=$(wc -c <"$engines/$dry.log")
dry_prefix() { head -c "$dry_bytes" "$engines/$dry.log" | sha256sum; }
dry_prefix >"$probe/dry-prefix.sha256"
step paper-stop
predecessor=$(sed -n 's/^TI_RUN=//p' <<<"$out")
test "$predecessor" = "$dry" || fail "B4 named the wrong dry run"
for unit in ti-adapter-boost ti-engine@boost ti-data.timer ti-reporter@boost.timer; do
  test "$(systemctl show -p ActiveState --value "$unit")" = inactive || fail "$unit is not stopped"
done
test -s "$engines/$dry.journal" || fail "the dry run left no journal"
dry_prefix | cmp - "$probe/dry-prefix.sha256" || fail "paper-stop changed the running log's prefix"
sha256sum "$engines/$dry".{log,journal} >>"$probe/dry.sha256"
sha256sum --check --quiet "$probe/dry.sha256" || fail "paper-stop changed dry-run evidence"
approval="$engines/approval-$paper.json"
for path in "$approval" "$engines/$paper.log" "$streams/$paper"; do
  test ! -e "$path" || fail "paper start would reuse $path"
done

# A5's manual edits, only in this container with the scripted fake Gateway.
grep -Fxq 'exec /usr/bin/python3 /opt/rehearsal/gateway-adapter.py "$@"' /opt/trend-investing/adapter-venv/bin/python3 || fail "the adapter is not using the rehearsal wrapper"
cmp /deploy/rehearsal/gateway-adapter.py /opt/rehearsal/gateway-adapter.py || fail "the fake Gateway is not installed"
sed -i 's/^TI_MODE=dry-run$/TI_MODE=paper/' /etc/trend-investing/engines/boost.env
sed -i 's/"mode": "dry-run"/"mode": "paper"/' /etc/trend-investing/engines/boost.config
sed -i 's/"mode": "dry-run"/"mode": "paper"/;s/"paper_sending_enabled": false/"paper_sending_enabled": true/;s/"con_ids": {}/"con_ids": {"SPY": 800000001}/' /etc/trend-investing/adapters/boost.json

withvars="paper-vars"
step paper-approve
test -s "$approval" || fail "no fresh paper approval"
# B4 reuses the dry-run book's run.env, engine and new-run warm-up blocks.
example="s/run-2026-10-24b/$paper/g;s/2026-10-26T19:59/2026-10-28T20:00/;s/2026-10-23/2026-10-26/g"
step recover-run-env 0 recover-run-env "$example"
step engine 0 engine-again "$example"
step recover-warmup 0 warmup
remap_expr='s/10800/900/;s/sleep 30/sleep 1/'
step recover-warmup-wait 0 recover-warmup-wait "$example"
remap_expr='s/^$//'
step paper-stream
# The login shell reads the host date, unlike the units on clock_at's
# Tuesday. Check the same B4 block without proof, then with Tuesday's proof.
# Each proof that does not cover Monday through Tuesday's New York midnight
# is refused before the adapter starts: none, Monday morning's (ending at
# Monday's midnight), and one whose period begins after Monday.
remap_expr='s/^today=.*/today=2026-10-27/'
mv "$flexdir/executions.json" "$probe/tuesday-proof.json"
monday='{"account_id":"DUX1234567","checked_at":"2026-10-26T09:30:00Z","covered_until":"2026-10-26T04:00:00Z","executions":[],"fetched_at":"2026-10-26T09:30:00Z","from_date":"20261020","query":"trades","section":"TradeConfirms","state":"read","to_date":"20261026"}'
late='{"account_id":"DUX1234567","checked_at":"2026-10-27T09:30:00Z","covered_until":"2026-10-27T04:00:00Z","executions":[],"fetched_at":"2026-10-27T09:30:00Z","from_date":"20261027","query":"trades","section":"TradeConfirms","state":"read","to_date":"20261027"}'
for proof in none "$monday" "$late"; do
  rm -f "$flexdir/executions.json"
  if test "$proof" != none; then
    printf '%s\n' "$proof" >"$flexdir/executions.json"
    chown ti-trader:ti-trader "$flexdir/executions.json"
    chmod 0640 "$flexdir/executions.json"
  fi
  if badout=$(run_block "$(block rehearsed paper-vars)"$'\n'"$(block rehearsed paper-adapter | remap)" 2>&1); then
    fail "B4 accepted an executions proof that does not cover Monday through Tuesday's midnight: $proof"
  fi
  # The reader's refusal and the coverage check share a prefix. A proof that
  # the reader accepts must be refused by the coverage check itself.
  expect='STOP: check ti-flex@boost and the Flex Trade Confirmation query for'
  test "$proof" != none || expect='STOP: check ti-flex@boost'
  grep -qF "$expect" <<<"$badout" || fail "B4 did not explain the proof $proof: $badout"
  test "$(systemctl show -p ActiveState --value ti-adapter-boost)" = inactive || fail "B4 started the adapter with the proof $proof"
done
rm -f "$flexdir/executions.json"
mv "$probe/tuesday-proof.json" "$flexdir/executions.json"
step paper-adapter
remap_expr='s/^$//'
step paper-timers
withvars=
python3 /deploy/rehearsal/paper-start.py "$engines/$dry.log" "$approval" "$engines/$paper.log" \
  "$streams/$paper/boost-2026-10-26.jsonl" || fail "the paper start did not match the approval and warm-up"
sha256sum --check --quiet "$probe/dry.sha256" || fail "the paper start changed dry-run evidence"
pass "B4: paper approved the latest completed dry run with the fake Gateway's book, kept the dry logs and delivered its own warm-up"
