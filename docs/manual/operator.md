# The operator tool: your kill switch, your approval, your clearance, your acknowledgement

*For the owner. How you tell a running engine to stop ordering, approve a
fresh run, clear a rebalance that is stuck, and acknowledge an alert so it
stops repeating, what each of these records, why it works this way, and
what can go wrong.*

## What it is

`operator` (source: `cmd/operator`) is a small command you run on the
server, **as the operator's user, `ti-operator`**: `sudo -u ti-operator
operator ...` (except `approve`, below). It never talks to IBKR and never changes a running engine's state
by itself. It writes your instruction down, checked, in a place the engine
reads, and the engine records it in its durable log as one of its inputs
before acting on it. That is the rule for everything a person tells the
system (ADR 0026, point 3): an instruction is a recorded input, never a
setting the program glances at, so the log always shows who said what,
when, and what the engine did next, and a replay of the log does the same
thing again.

**Run it as `ti-operator`.** The inbox belongs to `ti-operator`, and the
tool refuses to write when it is run as anyone but the inbox's owner, saying
`run it as the inbox's owner, sudo -u ti-operator operator ...`. It writes
each file mode `0440` in the inbox's group, the engine's, so the engine can
read it and nobody changes it by mistake: no user but root can write it
without first changing its mode, which only `ti-operator` or root can do
("Who can write an instruction", below). A file an earlier build of
the tool wrote `0640` is still read. The mode is only a courtesy: what
catches a hand edit is the engine's own check ([When a settled record fails
its check](#when-a-settled-record-fails-its-check)). `operator approve` is the exception: it reads the
previous run's log and writes an approval file, not an instruction in the
inbox, so run it as the engine's user, `sudo -u ti-trader operator approve
...`, into a folder `ti-trader` can read.

It has four commands:

| Command | What it records | Where it goes | When the engine acts |
| --- | --- | --- | --- |
| `operator kill-switch` | the kill switch engaged or released | the engine's operator inbox | before the engine's next input from the adapter |
| `operator rebalance-cleared` | your clearance of a rebalance that is stuck, or of a Boost order the adapter never sent | the engine's operator inbox | before the engine's next input from the adapter |
| `operator acknowledge` | your acknowledgement of one alert, by its alert key | the engine's operator inbox | before the engine's next input from the adapter; the reporter stops repeating the alert at its next run |
| `operator approve` | your approval of a fresh run, or of an account's first run with its starting book (`-first-run`) | an approval file you pass to the engine with `-approval` | when that run starts, as its second input |

## Reading the account

Use the `account_id` in the **installed** engine configuration. On paper
this is your IBKR paper account number, beginning `DU`. The shipped dry-run
files use placeholders (`joint` and `trad-ira`). Keep the instance name
(`boost` or `trad-ira`) in paths and unit names. A switch for another
account can go into the log and change nothing.

[The kill switch](#the-kill-switch) has a complete command. For the other
examples, paste this function into your shell on the server first. It reads
the file afresh as the engine's user, with the Python 3 the server installs.

<!-- rehearsed: engine-account -->
```sh
engine_account() {
  sudo -u ti-trader python3 -I -c '
import json, sys
a = json.load(open(sys.argv[1]))["account_id"]
if not a or a != a.strip(): sys.exit("invalid account_id")
print(a)' "/etc/trend-investing/engines/$1.config"
}
```

If the file cannot be read or the field is missing or empty, stop and check
the configuration. The quoted substitution passes an empty string on a
failed read. `operator` refuses an empty `-account` before writing anything.

## Who can write an instruction

An instruction counts only because it is yours, so the user that writes one
is an identity of its own, which the engine and every unit that reads data
from outside do not run as (ADR 0026, kill-switch amendment):

| Who | Runs as | What it can do with the inbox |
| --- | --- | --- |
| You, with `operator` | `ti-operator`, a system user with no login shell that the provisioner creates, in the engine's group `ti-trader` | owns the inbox, and writes the instructions |
| The engine | `ti-trader` | reads it through its group; cannot write it (and its unit mounts it read-only) |
| The adapter, the data job, the reporter and the dashboard | `ti-trader`, each sandboxed | cannot reach it (`InaccessiblePaths=`), and can write nothing under the engines' folders |
| Any other user | | nothing: the folder is mode `0750` |

So a defect in a unit that reads IB Gateway's data, Massive's answers or a
web request cannot write a `released` or an acknowledgement that the durable
log would show as yours. The engine checks this each time it starts. It
refuses an inbox its group or others can write to, one owned by root or by
the user the engine itself runs as, any inbox when the engine runs as root,
one others can read (the records are readable only through the group), and
one it cannot list and read (owned by a group it is not in, whatever the
mode, or a listing or a record it is denied), so a kill switch is never left unread while it
decides. On a host other than the server (the Mac mini, a container), the
inbox's owner is whichever user that host's engine does not run as: give the
folder to that user, in a group the engine's user is in, mode `0750`.

The engine writes nothing into the inbox. What it notes about each file
(`.delivered` and `.refused`, below) goes in its own folder beside the inbox,
the inbox's name followed by `-notes`
(`/var/lib/trend-investing/engines/<instance>/operator-notes` on the server),
mode `0700`. It creates that folder at its first start, and refuses to start
if the one there is another user's, others can write it, or it cannot list
it: a note settles a file for good, so a forged one could silence your kill
switch. For the same reason a `.delivered` or `.refused` file in the inbox
itself means nothing to the engine: whoever can write the inbox could
otherwise withhold an instruction as well as write one. Only the notes folder
settles a file. While it runs, an inbox the engine cannot list, or a file in
it the engine cannot open (one you put there by hand with another mode, for
instance), stops the run with the error: it may be a kill switch, and the
engine does not decide with it unread.

**Upgrading from a build that wrote its notes into the inbox.** An earlier
build wrote `.delivered` and `.refused` beside each file in the inbox; this
build does not read them, and it refuses to start while the inbox holds one,
naming the file, because a record that was refused (for a time ahead, say)
would otherwise be read again and delivered once that time passed. So before
the first start of this build, move every file that has a `.delivered` or
`.refused` beside it out of the inbox, with its markers
(`sudo mkdir /var/lib/trend-investing/engines/<instance>/operator-old` and
`sudo mv` them there); nothing the engine needs is lost, since the log holds
what was recorded. A file already recorded in a log still in the engine's
log folder is not recorded again (the log is the evidence), and the engine
notes it in its own folder.

## The operator inbox

Each engine is started with `-operator <folder>`, its inbox, a folder that
must exist. On the server you do nothing to set it up:
the provisioner creates `/var/lib/trend-investing/engines/<instance>/operator`
for each account, owned by `ti-operator` in the engine's group `ti-trader`,
mode `0750`, and the engine's service file passes it as `-operator`. Only by
hand (a host the provisioner did not set up, or a folder removed by
mistake), create it with `sudo install -d -o ti-operator -g ti-trader -m 0750
/var/lib/trend-investing/engines/<instance>/operator` and pass
`-operator` with it. The tool
writes one small file per instruction there, named by the time and the
kind of instruction, for example `20261017T143005Z-operator.kill-switch.json`.
Before handling a new input from the adapter, the engine reads the inbox.
It takes new instructions in file name order and writes each one it can
deliver to the durable log. The engine can still refuse an instruction
it has recorded. A switch it accepts applies to the orders it checks
from then on in that run until you change it.

The time a file states is the one you gave with `-at`, or the time you ran
the tool. A file written later with an earlier `-at` sorts, and is
recorded, as of that earlier time.

The file stays in the inbox afterwards; the durable log, not the inbox, is
the evidence. Once the engine has flushed an instruction to the log, it
writes a marker in its notes folder, under the file's name, ending
`.delivered`, saying where it was recorded. The run whose recording of an
instruction failed part-way ([engine](engine.md), "with incomplete
decisions") writes it no marker, though its input may be in the log. A
later start finds that input in the earlier log and then writes the marker,
saying the instruction is journalled in that log. That marker shows only
that the input is in a log, not that its decisions were released: check
which switch is in force ([Checking the switch](#checking-the-switch)). An instruction with a marker, or already recorded in any log
in the engine's log folder (including the one a crash resume continues), is
never recorded again, so moving a damaged log into `quarantine`, or
starting a run with its log in another folder, does not replay old
instructions that have a marker. An instruction without one (its recording
failed part-way and no later start has marked it yet) is skipped only while a log holding it stays in the
engine's log folder: quarantine that log, or start in another folder, and it
can be delivered again, so move its inbox file aside unchanged first. Leave
the markers in place.

**Never edit, remove, rename or relink a settled file while the engine
runs.** A file the engine has delivered, skipped as a copy or refused stays
in the inbox. At every later scan of the same run, before it delivers
anything, the engine hashes each file that run settled again, without
decoding it, and stops the run if one changed, is gone, or cannot be read
([When a settled record fails its check](#when-a-settled-record-fails-its-check)).

If a second file contains the same instruction, the engine marks that file
`.delivered` too and skips it. This works even when both files arrive
together. The marker points to the original input. Check that input for a
refusal before assuming the instruction took effect.

**If two files disagree under one ID**, the engine stops. For example,
engaging and releasing the switch for the same account at the same second
give the same ID. The error names the conflicting file, the ID, and the log
and sequence of the original input. The engine leaves the conflicting file
pending without a `.delivered` or `.refused` note. Renaming it leaves the
ID unchanged. Files before it in name order are delivered first; files
after it are left without a note until the next start, even a copy or a
file the engine cannot read. A file dated more than five minutes ahead
whose ID is already recorded is this conflict, not a refusal for its time.

Stop the adapter and [check which switch is in force](#checking-the-switch).
Compare the named file with the original log entry. Keep both unchanged
and [investigate the conflict](engine.md#when-two-inputs-share-an-id).
Once you know which instruction you intended, move the conflicting file
out of the inbox for safekeeping. If you still need a change, use the
operator tool with the current time to give it a new ID. Never add a note
by hand.

Your instructions count in the order of the times they state (ADR 0019,
amendment of 2026-10-17, "operator instructions count in the order of the
times they state", a rule the owner accepted on 2026-10-18). A kill-switch
file stating a time earlier than the newest kill switch the engine has
applied for its account is recorded in the log and refused, with no effect
(the refusal names the later one), so an old or backdated
`released` never undoes a later `engaged`, and the log still shows it was
tried. To change the switch, record it again with the current time.

Any instruction (kill switch, clearance or acknowledgement) stating a time more than five minutes after the engine's own clock (a slip in `-at`) is
never recorded: it would put every instruction stating the true time before
it. The engine refuses it. Record it again with the current time. Up to five minutes ahead is allowed, since the tool and the
engine may run on machines whose clocks differ by that much.

A file the engine cannot read (hand-edited, damaged, or holding more than
one record) is never used. What it holds cannot be told, so it could
repeat or contradict an instruction already recorded: the engine stops at
that file with no note, as for two files that disagree, and the files after
it wait. A file the system will not let the engine open (its permissions,
say) stops the engine the same way at its turn in name order. Either way
the files before it are delivered first.
The engine refuses a record file without recording it if a field name
appears twice or uses the wrong capitalization, even inside the payload.
It checks for repeated keys in nested objects before decoding field types.
For example, if an object in a clearance's `client_order_ids` repeats a
key, the error names the repeat before checking that order IDs are strings.
One the engine refuses (for another account, backdated before a later kill
switch, or a clearance that does not match) is recorded with no effect. The engine prints
`engine: refused operator record <file>` and the reason on its output
(`sudo journalctl -u ti-engine@<instance>`). The engine masks IBKR account
numbers in its output, including both numbers in a wrong-account refusal.
It tries to write the full reason in its private notes folder as
`<file>.refused`. If that fails, the refusal still stands.
See [What can go wrong](#what-can-go-wrong) before restarting.

If the engine cannot write an instruction to the durable log (a disk fault
while it is being written or flushed, or a log that has reached the most
records a run holds), the engine writes no note, stops the run with the
error on its output, and leaves the file as it was, so a kill switch is
never lost to a disk fault or a full log. A full log does not hold it:
start a fresh run (see [restart](restart.md)), and the engine records it
before the adapter's first input. After a disk fault the engine says only
that recording failed and the run stops: recover the log to see where it
ends ([restart](restart.md#resuming-after-a-crash)).

The adapter follows the engine's numbering: it reads the next number from
the engine's durable log before it sends ([IBKR adapter](ibkr-adapter.md)).
So the inbox is read only when the adapter sends something: a price, a
broker snapshot, an order report, the day's bars and close. With the adapter
stopped, or nothing arriving, your instruction waits in the inbox. A waiting switch cannot recall
an order already released. The decisions
the engine sends back carry the number of the last input it recorded, and
the adapter's next input carries the number after it. When the engine
records your instructions first and then refuses the adapter's input, the
refusal carries that number too, in its `sequence` field, and the adapter
continues from it. When one of your instructions could not be recorded,
or the engine could not record the adapter's input after yours (a log that
has reached the most records a run holds, or one input deciding more than a
run takes from one input), the refusal's `sequence` is the number of the
last instruction that was, says the adapter's input was not recorded, and
the run stops: a log missing a number could never be resumed, so the run
stops where its log ends. The adapter does not renumber its input: it
retries it with the number it first sent. When an instruction was recorded
before it, that number is taken, so a resumed engine refuses the retry as
out of order and the adapter stops for a person ([engine](engine.md), "was given sequence
N and not recorded"). The refusal's text in the adapter's log says
`recorded through sequence` and the number. The engine's own stop message
says it too when the exchange stopped before the adapter's input was
applied: an instruction or Flex input after yours failed to be delivered;
your own instruction or a Flex input was recorded with incomplete
decisions, or your own instruction was recorded and then failed after the
engine counted it; or a record delivered in that exchange took the adapter's
input's ID. When only the adapter's own input failed to be recorded, the
stop message does not say it. When the failure was a disk fault, on any
record of the exchange, the stop message, and the refusal when it reaches
the adapter, say only that recording failed, the run stops, and to recover
the log to see where it ends. The same holds with no instruction recorded first: when
the engine cannot record the adapter's input for either of those reasons,
its number is used up, so the refusal says so and the run stops; resumed, the
adapter's next input carries the input's own number again. (Before this
release a run carried on after that refusal and left a gap in its log that
could not be resumed.) Either way the engine writes the refusal to the
adapter first and only then stops, so a connected adapter always receives
it; if the adapter has gone away, or the refusal cannot be delivered, the
run still stops, within a couple of seconds, with the same error. An input
carrying a number already used or out of date is different. An input sent
again under its own ID, at the sequence it was sent with, gets its committed
reply again. A different input under a used number, or the same input at
another sequence, is simply refused; the refusal uses up no number, and the
run carries on.

When the engine records your instructions before the adapter's input, the
input is recorded under a later number than the one it was sent with. If
the adapter sends that input again to ask for its reply, it is answered
under either number, and refused under any other. After a restart the log
no longer says which number it was sent with, so it is answered under any
number from the first of the instructions recorded just before it. After a crash resume the engine prints `the adapter's
next input carries sequence N`; a resume that also records an approval
prints the number once, on the approval's line.

### When a settled record fails its check

A file is settled once the engine has delivered it, skipped it as a copy of
an instruction already recorded, or refused it. Each file the running engine
settles is kept in its memory with the SHA-256 and the size of the bytes it
decoded. At
every later scan of that run (the inbox read before an adapter input that
continues the stream), before anything is delivered, the engine reads each
of those files again and compares its hash, without decoding it (ADR 0026,
note of 2026-12-26). It never follows a link at a settled name and never
waits on a named pipe there: what it hashes must be a regular file. A file
whose size differs from the one it settled with has changed by that alone and
is not read, and no file is read past its settled size, so a large
replacement does not hold up the check. When the check fails, nothing in that scan is
delivered, not even a new file that sorts before the settled one, and the
run stops for a person. The stop message says `nothing was recorded in this
exchange`, and nothing of the failed file is ever decoded or applied.

**A settled file that changed:** `engine: the settled operator record <file>
changed since it settled (recorded sha256:<a>, now sha256:<b>)`, or, when its
size changed, `(recorded sha256:<a>, now <n> bytes, settled with <m>, not
hashed)`. The change is never applied. If you meant it as an instruction, record it again with the
tool, and [check which switch is in force](#checking-the-switch). Then follow
the recovery the message ends with, in this order:

1. Stop the adapter, then the engine.
2. As root, move the record first, unchanged, into `operator-old` beside the
   inbox, overwriting nothing:
   `sudo mkdir -p /var/lib/trend-investing/engines/<instance>/operator-old`
   and `sudo mv -n /var/lib/trend-investing/engines/<instance>/operator/<file>
   /var/lib/trend-investing/engines/<instance>/operator-old/`.
3. Confirm the record is no longer in the inbox. If `mv -n` left it there
   because `operator-old` already holds that name, move nothing else and ask.
4. Only then move its notes, `<file>.delivered` and `<file>.refused` (each one
   that exists), from `operator-notes` into `operator-old` the same way.

Never delete or edit a note. Never move a note alone while its record is in
the inbox: the record would then be read again, and one refused for a time
ahead would be delivered once that time passed. Do not move the notes
folder aside to clear this. When several files changed, the message names
each, in file-name order, and the recovery applies to each. Finish all four
steps once you start: a recovery stopped after moving the record and before
moving its notes is not reported at the next start in this build (see "What
this check does not cover yet", below), so move the notes before you start
the engine again.

**A settled file that is missing:** `engine: the settled operator record
<file> is missing (recorded sha256:<a>, now: missing)`. Someone removed or
renamed it while the engine ran. Stop the adapter, then the engine, and
[check which switch is in force](#checking-the-switch). The record is already
out of the inbox. Create `operator-old` if it is not there (`sudo mkdir -p`,
as in step 2 above); if it was renamed within the inbox, move that file into
`operator-old` first (as root, `sudo mv -n`, then confirm it left the inbox).
To find a renamed copy, compare `sha256sum` of the inbox's `.json` files with
the recorded hash the message prints. Then move its notes, `<file>.delivered`
and `<file>.refused` (each one that exists), into `operator-old`.

**A settled file that is no longer a regular file:** `engine: the settled
operator record <file> is no longer a regular file (<type>) (recorded
sha256:<a>, now: not hashed)`. Someone replaced it while the engine ran with
a symbolic link (even one to identical bytes), a directory, a named pipe or
another entry that is not a regular file. The engine did not follow or read
it. Follow the recovery above for it, moving the entry itself, not what it
points to (`mv` moves a link, not its target), and then its notes.

**A settled file that cannot be read:** `engine: the settled operator record
<file> cannot be re-read to check it (<error>) (recorded sha256:<a>, now:
unreadable)`. Its owner or mode was changed while the engine ran, or the disk
failed. Stop the adapter, then the engine. First, as root, give it back its
owner and mode without changing its bytes (`sudo chown ti-operator:ti-trader
<file>` and `sudo chmod 0440 <file>`). Its bytes were not compared, and
nothing checks this record again in this build, at a later scan or at the
next start (below), so do not wait for a later check: compare it yourself.
Run `sudo sha256sum <file>` and compare its hex with the recorded hash the
message prints (the part after `sha256:`). If it differs, or the file still
cannot be read, follow the recovery above: the record first, then its
notes. If it matches, confirm the engine's user can read it before you
start: `sudo -u ti-trader cat <file> > /dev/null`.

After either recovery, resume the run ([restart](restart.md)).

**What this check does not cover yet.** The hashes live only in the running
engine's memory, so the check covers the files that run settled, until it
stops. At the next start a file settled by an earlier run is settled by its
note and is not read again: an edit made while the engine was stopped, or
before a restart, is never applied, but it is not detected either, and a
settled file removed while the engine was stopped is not missed. Writing the
hash into each note and checking every settled file at each start is not
built yet ([Not built yet](#not-built-yet)). Anyone who can write the inbox
(`ti-operator`, or root) can change a settled file while the engine is
stopped; the inbox's owner and mode are what stand against that.

## The kill switch

**If orders must stop now, [stop the adapter first](engine.md#your-instructions-while-it-runs).**
For Boost, run the whole block below. For the Traditional IRA, change the
first line to `instance=trad-ira` or copy [the IRA command](states-and-kill-switch.md#the-kill-switch).
To turn the switch off, change `engaged` to `released` and give the reason.

```sh
instance=boost
account=$(sudo -u ti-trader python3 -I -c '
import json, sys
a = json.load(open(sys.argv[1]))["account_id"]
if not a or a != a.strip(): sys.exit("invalid account_id")
print(a)' "/etc/trend-investing/engines/$instance.config") &&
sudo -u ti-operator operator kill-switch -inbox "/var/lib/trend-investing/engines/$instance/operator" \
  -account "$account" -state engaged -by owner -detail "emergency stop"
```

`-state` must be `engaged` or `released`; anything else is refused, so the
switch is never turned off by a typing slip. `-at` sets the time (RFC 3339);
without it the tool uses the current time, to the second. It prints:

```
recorded operator.kill-switch:<account …01>:2026-10-17T14:30:05Z (engaged) in <inbox>/20261017T143005Z-operator.kill-switch.json; the engine delivers it before the adapter's next input and journals it in its durable log
```

An [engaged switch](states-and-kill-switch.md#the-kill-switch) refuses
every order except the margin account's one sale back to 98%. The engine
state does not change.

### Checking the switch

**If you need orders stopped now or cannot establish acceptance, stop the
adapter first, then the engine.** Check open orders in IBKR's own app,
cancel working orders there and confirm none remain. Follow
[Your instructions while it runs](engine.md#your-instructions-while-it-runs)
and [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely).
Even an engaged switch cannot recall a released order or block the margin
account's sale back to 98%.

1. **Received in the inbox.** Keep the ID and file name from the tool's
   `recorded` line. The tool's receipt, flag diagnostics and errors and the
   engine's output replace a JSON `account_id` value with `<account>`. An
   unknown flag can appear twice, in the usage on standard output and the
   error on standard error. Both copies hide the account the same way.

   Elsewhere the mask keeps the last two characters, as in `<account …01>`.
   The upper-case shapes in `internal/accountid` count as whole words and
   inside longer words, so `runAB12345.log` prints as `run<account …45>.log`.
   Lower- and mixed-case matches must start a word, including just after
   an escape. A live number needs `u` followed by at least seven digits.
   A paper number needs `du` and at least four digits, or `du` or `df` and
   at least five letters or digits including a digit. Letters can precede
   the first digit, so `dfABC1234` prints as `<account …34>`.
   A lower-case suffix after a complete upper-case ID stays visible.
   For example, `DU12345a678` prints as `<account …78>`, but
   `rundu0000001.log` stays visible. Check names before sharing output.

   A literal backslash can look like the start of an escape. The mask
   checks both readings, even when quoting doubles the backslash.
   For example, `\u1234567.log` prints as `\<account …67>.log` and
   `\u2028du1234567` prints as `\u2028<account …67>`. A number can also
   start inside a possible escape, so `\xDF1234567` prints as
   `\x<account …67>`. If an escape cannot be parsed, the mask takes the
   whole run after the backslash when it ends in an account or contains
   a lower-case live number. For example, `\qu1234567copy` prints as
   `\<account …py>`. Those last two characters belong to the whole run.

   The mask keeps a valid inbox timestamp whole, even in a path like
   `inbox\20261017T143005Z-operator.kill-switch.json`. An impossible date
   or time leaves the account-shaped part masked. For example, February
   2026 has no 29th, so `\20260229T123456Z` prints as `\20260229<account …56>Z`.

   A long `df` account can look like a hash. The mask keeps the lower-case
   hexadecimal values below only when it recognises the label. In `\build`
   or `\boost`, the `b` could belong to a backspace escape. In `\\ntw-`
   the `n` can be part of `ntw`. In each case a following `df` number
   stays masked.

   | Where the value appears | Hex digits |
   | --- | ---: |
   | After `sha256:`, for comparison with `sha256sum` | 64 |
   | After `operator-run-approved:first-run:<start>:` in a first-run approval ID, where the start is a real UTC time in the form `2026-10-17T14:30:05Z` with no fractional seconds | 64 |
   | After `tw-` in a client order ID | 24 |
   | After `:delivery:` in an `incomplete-read` key with an instance and a real UTC start time (an impossible time such as month 13 or second 60 leaves the value masked) | 16 |
   | After `build ` in a short commit ID, only if its upper-case form fails the account check in `internal/accountid` (so `build df1234567` prints as `build <account …67>`) | 7–11 |
   | After `build ` in a full commit ID | 40 |
   | After `boost/MAJOR.MINOR.PATCH+` or `momentum/MAJOR.MINOR.PATCH+` in a strategy version | 40 |
   | After `-dirty-` in a dirty build stamp after `build ` or `build "`, where the stamp before `-dirty-` is a 7–40 digit hex commit, a `vMAJOR.MINOR.PATCH` release tag, or such a tag followed by `-<count>-g<commit>` (as in `build "v0.1.375-5-g58863d011-dirty-<fingerprint>"`) | 12 |

   For the strategy version and release tag exemptions, the mask requires
   each version number and commit count to have at most nine digits and
   no leading zeros. The count must be at least 1. With a tag in any other
   form the fingerprint is masked if it is account-shaped (`df` followed
   by a digit).

   The inbox file and durable log keep the full ID.
   The engine reads the file only before its next input from the adapter.
2. **Journalled.** Look for the same masked ID and the input sequence in
   the engine's output, for example
   `engine: recorded operator input operator.kill-switch:<account …01>:2026-10-17T14:30:05Z at sequence 2`.
   The `<file>.delivered` marker points to that input too. Both can appear
   **before a refusal**. Two accounts can share an ending. Check the instance
   and the current run's durable log with the commands below. If the log
   has no refusal marks, match the full account, time, action and detail in
   `journal-query operator`.

   If the log holds **any** refusal mark (from rules 1.43.0), the report
   withholds all four fields, the input type and who recorded it for every
   request, even earlier ones: every cell but `journal` and `seq` reads
   `(withheld)`, except that a refused rebalance clearance's action reads
   `refused, not cleared` ([Refused reports](journal-query.md#refused-reports)).
   Read each indicated line privately on the server. For example, if the
   `journal` column says `<run>.log:line 8` for Boost, run
   `sudo -u ti-trader sed -n '8p' /var/lib/trend-investing/engines/boost/<run>.log`.
   Use the line number from that column. It counts the header and commit
   lines. The report's `seq` counts records including decisions, and the
   delivery marker counts inputs.

   Find your `operator.kill-switch` input by matching the payload's
   `account_id`, `as_of`, `engaged` (`true` to engage, `false` to release)
   and `detail` to your request.
   The `-account` filter still selects by the recorded account.
3. **Accepted.** Check the engine's output through the end of that delivery
   for the same file. There must be **no** `engine: refused operator record
   <file>` line and **no** `<file>.refused` in `operator-notes`. Check both.
   The engine can fail to write the note. Then check which switch is in
   force, as below.

For Boost, use these commands. For the IRA, change `boost` to `trad-ira`
throughout. Replace `<run>` with `TI_RUN` from that instance's `run.env`,
and `<id>` and `<file>` with the masked ID and file name exactly as the tool
printed them, including the angle brackets and ellipsis. If the first command
shows nothing, that proves nothing by itself: after a crash, or once old
journal entries are gone, an instruction can be in the log without that line.
The third command shows whether it was recorded.

```sh
sudo journalctl -u ti-engine@boost --no-pager | grep -F -e '<id>' -e '<file>'
sudo -u ti-trader ls -l /var/lib/trend-investing/engines/boost/operator-notes/
sudo -u ti-trader journal-query operator /var/lib/trend-investing/engines/boost/<run>.log
sudo -u ti-trader sed -n 2p /var/lib/trend-investing/engines/boost/<run>.log | grep -o '"account_id":"[^"]*"'
```

Read the whole run in record order. A fresh run starts **released**. A
resume includes the records it resumed. The last command prints the
`account_id` in the log's first input (the configuration). If it differs from the installed file,
stop and investigate. Count only valid `kill-switch` inputs for that
account. Skip a request whose stated time is earlier than the last accepted
one. At equal times the later record wins. Your request must pass those
checks. The **last accepted switch** gives the state now, `engaged` or
`released`.

`journal-query operator` lists requests, including those journalled and
then refused. A rebalance clearance the engine marked refused reads
`refused, not cleared`. The report gives no verdict on a switch request
or current switch state. `journal-query refusals` can show an **order**
refused by the switch, never the refusal of the switch instruction.
If the evidence is missing or unclear, follow the stop procedure above.

### After you release the switch

**Boost tries again at its next decision.**
Normally Boost orders only when its target changes (ADR 0026, point 2,
"Boost"). But an order the switch refused is planned again at the next
decision, after the market's next close: Boost works out the difference
between what the account holds and the target in force, and orders that.
If you engaged the switch while Boost wanted to buy, the buy goes at the
first close after you release it that decides, while the account is
Normal; if Boost wanted to sell, the sale back
to 98% has gone anyway, and the next decision sells whatever is still above
the target. While the switch stays on, each close plans the order again and
the switch refuses it again, so you see one `kill-switch` refusal per close
in the journal, but the reporter alerts you only for the first one of each
engagement (a log written before the engine marked that first refusal
alerts for every one). A close that withholds its decision (no bar, or no account
snapshot as of it) plans nothing, so the order waits for the next close
that decides.
This applies to any refusal that leaves the engine Normal (the kill switch,
or an IBKR snapshot that is too old); a refusal while the account is
Degraded or Halted follows that state's own rules
([states-and-kill-switch](states-and-kill-switch.md)). The owner decided
this on 2026-10-18. The momentum IRAs plan afresh at every decision time, so
their next rebalance orders as usual.

## A rebalance clearance

An IRA's monthly rebalance sends its sells, then its buys once the sells
are done. While any order of a rebalance is still working, the next
month's decision is held back (`rebalance-in-progress`) and nothing more is
sent (ADR 0026, point 5). Normally IBKR reports every order finished. If an
order is stuck, you deal with it at IBKR (cancel it, or confirm it is gone)
and then clear the rebalance. For the Traditional IRA, first define
[`engine_account`](#reading-the-account) in the same shell:

```
sudo -u ti-operator operator rebalance-cleared -inbox /var/lib/trend-investing/engines/trad-ira/operator \
  -account "$(engine_account trad-ira)" \
  -decision <decision ID from the log> \
  -orders <client order id>,<client order id> -by owner -detail "cancelled both at IBKR"
```

The clearance must name the rebalance's decision and **every** order of it
that is still open, no more and no fewer. The engine refuses anything else
(a different decision, a missing or extra order, nothing in progress), so a
clearance never means more than you said. Once the engine accepts it, those orders
count as finished, the rest of that rebalance (its buys, if still waiting)
is never sent, and the next decision time decides afresh. Use `journal-query orders` and
`journal-query fills` to check each client order ID. Match each execution ID
to IBKR and count only accepted fills. Check IBKR's open orders too. Never
clear an order if you cannot tell which trades belong to it. Follow the
[missed-rebalance runbook](../runbooks/missed-rebalance.md).

A cleared IRA **sell** that IBKR never reported ended still counts as being
sold until a fresh run (ADR 0026, point 2.5), so a later month's exit of that
holding is held back, and pages you. Start a fresh run once IBKR shows no open
order, before the next month-end if you can. If the engine is Halted, or
Degraded on that holding, the run's approval must also clear that incident
(`-clear-incident`), or the sell stays refused.

For an IRA, clear only after IBKR shows the order finished, and never an order
IBKR shows traded when the engine's log lacks the fill
([IBKR adapter](ibkr-adapter.md), "Before any IRA clearance below"). A later IBKR
report on a cleared IRA order is refused, and the adapter stops (below, "A
report on a cleared order"). The reporter reads the clearance the same way, so that report
also raises the urgent "venue report not read" alert. The Traditional IRA's
running engine reads a clearance this way, including one for a rebalance
that a fresh run's approval carried in.

For Boost (the joint account), a clearance means something else: it
settles one order the adapter **never sent**, after `relay.py resolve
--never-sent`, so IBKR should have nothing to show for it. Name the decision that released it and that order. Boost then
stops listing it as an order IBKR has not ruled on (`undecided_orders`),
records it under `cleared_orders`, and nothing else changes; reconcile and
start a fresh run ([boost](boost.md)). Boost refuses a clearance of an
order IBKR has already named, even only as "submitted" (that order was
sent and its verdict is still to come), one that IBKR lists among its
open orders, a clearance that names any other order, and every clearance
in dry-run, where no order is listed. If IBKR reports on a cleared Boost
order after all, the clearance was wrong: Boost refuses the report, and the
adapter stops, as for an IRA.

**A report on a cleared order** stops the adapter, not the engine. The
engine records the report and its refusal and keeps running: `systemctl`
shows it active, and the refusal itself makes the account neither Degraded
nor Halted. The adapter's unit is the one that fails, and you are paged for
it; its journal (`journalctl -u ti-adapter-boost`, or `ti-adapter@trad-ira`)
ends with `adapter stopped: EngineRejected: the engine refused the input:
...`, naming the order. It keeps that report and does not restart by itself;
started again on the same run, it asks again, gets the same refusal and
stops again. Meanwhile nothing more is sent and no reading reaches the
engine. So:

1. Stop the engine yourself and reconcile with IBKR.
2. If the ended run also released an order the adapter never sent, settle it
   now, before the approval, with `relay.py settle-ended-run`
   ([re-delivery](redelivery.md), the point "An order an ended run left
   unsent").
3. Approve the fresh run with the book you read in IBKR after that
   (`-positions`, `-cash`, `-currency`; [restart](restart.md), "What the
   approval says"). The engine never booked what the refused report says, and
   any report after it never reached the ended run's log, so without your
   book the fresh run's first reading can differ from what the log gives and
   halt the account.
4. Start the fresh run, then settle the report the adapter still holds with
   `resolve --run-ended` ([re-delivery](redelivery.md)). Take the whole input
   ID from the `id` field in the pending file because the stop message can
   mask part of it. Then start the adapter. Nothing is counted twice.
   The command never sends the report to the fresh run, and a fill made
   before your approval's time is taken as already in the book you stated.

You no longer need a clearance for an order whose day ended before the
adapter could send it, or for one IBKR can never accept: those are
**retired** (next section), and a retirement ends the order in the engine
and lets it plan again, which a Boost clearance does not.

## Retiring an order the adapter can never send

Sometimes the adapter refuses an order before writing "about to send", so
the order never leaves the adapter (the owner's decision of 2026-10-22;
[order lifecycle](order-lifecycle.md), "An order IBKR can never accept"):

- **Its session is over** (it was for a day that has ended). The adapter
  retires it **by itself**. You do nothing; you get a routine message.
- **IBKR can never accept it as it stands**: it is not a limit order, its
  quantity is finer than the account's configuration allows (for Boost, any
  fraction of a share), or there is no usable IBKR contract number for the
  stock (neither the adapter's configuration nor a recorded mark names one,
  or what they name is invalid or disagrees). The adapter **stops at that order** and you
  are paged ("order ... not acknowledged"). Once you have found the cause,
  you retire it yourself.
- **It is outside a hard limit** (`adapter-limit:<name>`, the adapter's
  own check of the limits: [momentum](momentum.md), "The hard limits in
  plain words"). The adapter stops at it and you are paged, as above, and
  you retire it the same way. The account is not made Degraded by itself,
  so restarting the adapter before you retire the order stops it at the same
  order and pages again, even after that order's session is over: that is
  expected, not a new fault.

For either stop, retire the order with the adapter's own command, run on the
server from the folder that holds the adapter's code:

```
cd /opt/trend-investing/adapter
sudo -u ti-trader python3 adapter/ibkr/relay.py retire \
  /var/lib/trend-investing/adapters/boost/pending.json <client order id> \
  --by <your name> --reason "no contract number for SPY; added to con_ids"
```

**Who may run it.** Only you, the owner, with the adapter **stopped**. It is
a command of the adapter (`relay.py`), not of `operator`, because it settles
the adapter's own record of the order as well as telling the engine. Run it
as the user that owns the adapter's files, `ti-trader` on the server (`sudo
-u ti-trader ...`, which only an administrator can do); it refuses to run as
root or as any other user, and refuses while an adapter holds the pending
file. `--by` must name you; the adapter's own name (`adapter`) is refused.

**What it accepts.** Only the order the adapter stopped at for a shape IBKR
can never accept or a hard limit, for the input it stopped on, and not yet handed over. It
refuses a typo (it names the order it is refusing), an order the record
marks as sent or about to be sent, an order the adapter stopped at for any
other reason (a login that does not manage the account, sending switched
off, no order number from IBKR yet: fix those and start the adapter again),
and nothing stopped at all.

**What it records.** Three things, in this order, beside the adapter's
pending file: an `execution.order.retired` input in the adapter's outbox
for the engine (reason `owner retired`, your name as who retired it, your
reason as its detail, and the time); a line `"decision": "retired"` in
`PENDING_FILE.handover.decisions` with your name, reason and the session
date; and the order marked never sent. It is a refusal of an order that
never left the adapter, never a cancel of an order at IBKR. When you start
the adapter it checks IBKR once more (if IBKR shows the order after all, it
stops: [re-delivery](redelivery.md)), goes on past the input it stopped on,
and sends the retirement to the engine, which journals it and re-plans at
its next decision. You then get one routine message, "order ... retired
(owner retired)".

## Acknowledging an alert

A Degraded, Halted or reconciliation alert, and for an IRA a withheld month,
a withheld pick or a sell held back, when it needs action, is sent again every
`-repeat-interval` (30 minutes on the server), around the clock, overnight
and at weekends included, until you acknowledge it
([alerts](alerts-and-dashboard.md), "Repeated until you acknowledge it" and
"When the reporter runs"). A pending cash read that is for information is
sent once and needs no acknowledgement ("Action needed or for information"
there). If ntfy or Pushover shows `[redacted]` for the alert key,
[identify the live incident and its full key on the server](alerts-and-dashboard.md#account-numbers-on-the-phone)
before acknowledging it. `-account` is the IBKR account ID the key ends
with: the part **after the last `@`** in the full key (on paper it begins
`DU`), never the instance or strategy name (`boost`, `joint`, `trad-ira`). It
must match the [installed account](#reading-the-account). Paste the whole
key, including that ending, and let the shell take the account from it
(`${key##*@}` is everything after the last `@`) rather than typing the
number. The snippet below takes the installed account from the engine's
configuration (`engine_account`) and checks the key's ending against it
before anything is written. For Boost, after defining `engine_account` above
(for the IRA use `instance=trad-ira`):

```sh
instance=boost
key='<paste the whole alert key here>'
account=$(engine_account "$instance") &&
[ "${key##*@}" = "$account" ] &&
sudo -u ti-operator operator acknowledge -inbox "/var/lib/trend-investing/engines/$instance/operator" \
  -account "$account" -alert "$key" -by owner -detail "seen, reconciling at IBKR"
```

If the key's account is not the installed one, the `[ ... ]` test stops the
line and nothing is written: check the key and the instance. `operator
acknowledge` makes a narrower check of its own: it compares `-account` with
the key, not with the installed account. When the key holds an `@` and
`-account` is not exactly the part after its last `@`, it refuses at once,
exits non-zero and writes nothing (the error says `-account "..." is not the
account the alert key ends with "..."`). It cannot tell whether `-inbox` is
the right engine's inbox, so choosing the right instance is still yours. A
key with no `@` names no account, so the tool cannot check it; the engine
still refuses one recorded for another account than it decides. This check
is in the operator built from this repository; the server's `operator`
stays on its hand-installed build until the first `sudo ti-release --engine`
install (a hand-copied engine leaves `operator` where it is; see the "Built
today and not built yet" table). Until then a mismatched acknowledgement is
recorded as before. If its `-account` is not the account that engine decides,
the engine refuses it. If `-account` is that engine's account but the key
ends with another account, the engine takes it, yet it matches no alert, so
the alert keeps repeating with no refusal note: check the key's ending.

Put the key in single quotes: it can hold `|` and other characters your
shell would otherwise read. `-detail` is optional here; `-at` works as for
the other commands. It prints:

```
recorded operator.alert.acknowledged:<account …01>:2026-10-17T14:30:05Z (alert engine-state:halted:…@<account …01>) in <inbox>/20261017T143005Z-operator.alert.acknowledged.json; the engine delivers it before the adapter's next input and journals it in its durable log
```

What you see next: the engine writes the acknowledgement to its durable log
when it takes its next input from the adapter (it decides nothing from it).
With the engine stopped, or with no input arriving, nothing is journalled and
the alert keeps repeating until the engine runs again. From the reporter's
first run after it is journalled with the right account and key, that alert is sent no more, on any channel: no more
ntfy messages and no more Pushover pages. Pages already sent expire on
your phone by themselves. The alert is not marked
anywhere else, and a new alert (the account going Halted again later, say)
has a new key and repeats until you acknowledge that one.

Acknowledging changes nothing else. The account stays Degraded or Halted, and
the kill switch where it was, until you recover it
([reconciliation runbook](../runbooks/reconciliation.md)). An
acknowledgement is not refused for stating an earlier time than another
instruction: it changes no state, so the order it counts in does not matter.
A key that names no alert is recorded and
does nothing; a misspelt key leaves the alert repeating, so check the next
run stops it. The tool does not check the key against the alerts: it cannot
see them, and the log is the only evidence of what you acknowledged.

Two acknowledgements in the same second share a file name, so the second is
refused; run it again with `-at` a later second than the one refused, or
without `-at` once that second has passed.

The engine refuses an acknowledgement more than five minutes ahead or
one it cannot decode before it reaches the log. It journals one for another
account and refuses it. Check the engine's output for the file name and
its notes folder for `<file>.refused`. The reporter ignores a wrong-account
acknowledgement and the alert keeps repeating. Check the account and key,
then record it again with the current time.

## An approval

A fresh run (anything but a crash resume: see [restart](restart.md)) starts
only with your approval. `operator approve` writes it from the previous
log itself, so you do not copy hashes and states by hand. First define
[`engine_account`](#reading-the-account) in this shell. Here is Boost's
command. For the Traditional IRA replace `boost` with `trad-ira` throughout:

```
sudo -u ti-trader operator approve -log /var/lib/trend-investing/engines/boost/<latest run>.log \
  -account "$(engine_account boost)" -by owner -out /var/lib/trend-investing/engines/boost/approval-<new run>.json
```

It reads the log and states what it ends in: its file name and the
fingerprint of its last record, Boost's latch, and the incident it ended
in (Degraded or Halted; which instruments, and `total-cash` when a
[reconciliation](reconciliation.md) found cash it could not explain; and
for Boost, whether that incident's one sale back to 98% was already attempted; an IRA makes no such sale, so its approval does not mention one, and `-sale-attempted` on an IRA's log is refused). That incident is carried into the
new run unless you clear it with `-clear-incident <incident id>`, which is
the step ADR 0019's recovery procedure ends with, after you have reconciled
the account. It prints what the approval says and the next step:

```
run-2026-10-20.log ends with Boost latched false; the approval carries incident engine-state:joint:… in force, halted, its one sale back to 98% attempted true
wrote <file>: start the fresh run with -approval <file> (docs/runbooks/durable-log.md, "Restarting an engine")
```

For an IRA (the log is a momentum run's), the approval states no latch: it
states the rebalance the log ends with in progress, read from the log's
orders and the run's record of the approval it accepted, or that none is
(`operator.run.approved` from schema version 6; this build writes version 8;
ADR 0026, point 5). A restart
mid-rebalance sends nothing for that decision time until you clear it, so a
log that ends mid-rebalance prints the rebalance, its phase (`sells-working`:
its sells were working and its buys never planned; `buys-working`: its buys
were working), the clearance to record, and the order to do it in. The fresh
run refuses IBKR's report on those orders and the adapter stops, so every
order must have ended at IBKR **before** the adapter starts on the fresh run.
The message ends its first line with the incident the run ended in, then
numbers the steps of the runbook's "A restart mid-rebalance" for an engine that
is already stopped. If the engine is still running, do not follow them: the
runbook's section says what to do instead, under "If the engine is running the
rebalance it released itself" or "If the engine is running a fresh run whose
approval carried the rebalance in". Every book the approval states must have
been read in IBKR after step 2. If the approval was written before steps 1 to 3
were done, or its book was read before step 2 finished, do them and write a new
approval to a new output file before step 5. The last line names the file
written; step 5 uses the approval that meets both conditions:

```
run-2026-10-30.log ends mid-rebalance: targets-decided:<account>:2026-10-30T20:00:00Z, decided at 2026-10-30T20:00:00Z, sells-working, orders <id>, <id> not terminal; the fresh run sends nothing for it, and decides no later month, until it is cleared; it ended normal
The fresh run refuses IBKR's report on these orders and the adapter stops, so every order must have ended at IBKR before the adapter starts on the fresh run. The steps below are for an engine that is already stopped. If the engine is still running, do not follow them: see "If the engine is running the rebalance it released itself" or "If the engine is running a fresh run whose approval carried the rebalance in" in docs/runbooks/missed-rebalance.md, "A restart mid-rebalance". If the engine is already stopped, in this order: (1) keep the adapter and the engine stopped, stopping the adapter first; (2) end every order of the program's at IBKR, until none is open or cancel-pending, then wait for the end of the session; (3) check each IBKR execution against `journal-query fills` on the run that released the orders: match the order reference to `client_order_id` and the execution ID to `fill_id`, compare shares for each match, count each execution once and only if `engine` says `accepted`, and check again that IBKR shows no open order; if either ID is uncertain, a row says `refused` or `not recorded`, or either side has an unmatched trade, do not clear or restart: keep the adapter stopped and ask the developer; (4) write the approval, as this command does; every book it states must have been read in IBKR after step 2; if this approval was written before steps 1 to 3 were done, or its stated book was read before step 2 finished, do them, then write a new approval to a new output file, before step 5; (5) start the fresh run's engine with the approval, leaving the adapter stopped (docs/runbooks/durable-log.md, "Start a fresh run after an earlier one"); (6) record `operator rebalance-cleared -decision targets-decided:<account>:2026-10-30T20:00:00Z -orders <id>,<id>`, with the inbox and account as in "A stuck rebalance"; (7) start the adapter
wrote <file>; step 5 uses the approval written after steps 1 to 3, with any stated book read in IBKR after step 2
```

The engine checks the approval's rebalance against the log before it starts
([restart](restart.md), "Starting a fresh run"). An IRA's first run is
approved with `operator approve -first-run -strategy momentum ...` (the
default `-strategy` is `boost`); **leave out `-state-dir`** with `-strategy
momentum`. A Boost first run requires `-state-dir`, the state directory in
full, and is refused while its `quarantine/` holds any entry
([A log set aside in quarantine](restart.md#a-log-set-aside-in-quarantine)). The engine starts a dry-run first run
without an approval, but approve it too when an adapter feeds it: with no
starting book to compare, its first reading halts the account
([first dry-run day](../runbooks/first-dry-run-day.md)).

If the kill switch was engaged when the previous run ended, it also says so:
a fresh run starts with the switch released, so record it again with
[the account's command](states-and-kill-switch.md#the-kill-switch) before you start the engine. The
engine reads that record before the fresh run's first input from the
adapter, before any order is checked.

`operator approve` takes the incident's sale attempt from the log. After a
hand sale the log does not know about, approve with the book as it is after
your sale (`-positions ... -cash ... -currency USD`, typed right after
reading the book in IBKR, below), or the fresh run halts on its first reading
as unverifiable, and, when the sale was the incident's own, add
`-sale-attempted`: the approval then states the incident's one sale back to
98% as attempted, so the fresh run never makes it, and the tool prints "stated
by -sale-attempted". The flag requires the book: without `-positions`,
`-cash` and `-currency` it is refused. Do not edit the file the tool wrote.
The flag is refused, and nothing is written, unless the log ended in an
incident whose sale it does not record as attempted: not when the log ended
normal, not with `-clear-incident` (that leaves no incident in force), not
with `-first-run`, and not when the log already records the attempt (the
approval then carries it attempted, so leave the flag out).

**A sale the ended run released and the adapter never sent.** If the run
ended while the adapter still held such an order, settle it first with
`relay.py settle-ended-run` ([re-delivery](redelivery.md), "An order an
ended run left unsent"), then add `-never-sent PENDING_FILE.never-sent`.
Settle with the engine stopped: the command refuses while the engine
holds its instance lock (`engine.lock` in its state folder, held for as
long as it runs, a resume included). A sale whose only evidence is a
decision an earlier build recorded with no input or no run is never
settled: it stays attempted, so sell it by hand if it is still needed.
The tool checks each settlement in the file against the log by the
engine's own retirement rule, and a sale back to 98% it settles is stated
not attempted, with one more of the incident's sales retired and the
settlement carried as its evidence; it prints "settled by the adapter as
never sent" for each. Beside `-sale-attempted` (you sold by hand) the
order is still retired, but the sale stays attempted as you state, and
the tool prints that the fresh run makes no sale. It stays attempted too when
the log shows an earlier sale of the incident may have reached IBKR
([engine](engine.md), "A refused report from IBKR, and the order it names");
the tool then names that sale. Settlements of another log in the file are left
out. A settlement the log does not bear out (the order was reported on or
executed, so it was sent; another input released it; it does not describe
the order as released) refuses the approval, naming the order, and
nothing is written.

**A refused report on a sale.** The engine keeps a report from IBKR that it
refused (a fill for more shares than the order, say, one at a version it
does not read, or a cancellation that gives the sale another order's IBKR order
ID) in its log, but nothing the report says counts. So the order
may have filled, or still be working, and neither the approval nor the fresh
run knows. When the log holds one on a sale, whether the run ended normal or
in an incident, `operator approve` names it, and **writes no approval until
you state the book** (`-positions`, `-cash` and `-currency`):

```
operator: no approval is written without a stated book: run-2026-10-20.log may hold a sale its last close does not show
CHECK IBKR FIRST: the engine refused report(s) from IBKR that may be about a sale, so it may have filled or may still be working, and the fresh run knows nothing of what they say:
  sale <client order ID> (20 SPY): execution.fill <input ID>, refused: <why>
before you start the fresh run, find the order in IBKR's open orders and trades (its orderRef is the client order ID above; where a line gives none, or IBKR shows no order with it, check every order and trade), cancel what is still working, wait until IBKR shows it filled or cancelled, and only then read the holdings and cash and approve again with that book, whether or not it sold anything: -positions SYM=shares,... (empty when none) -cash <TotalCashValue> -currency USD; if IBKR shows a fraction of a share, don't round it: stop and raise it
```

Do what it says, in that order, then run the same command again with the book
added. The approval is then written, and the message is printed once more,
saying that the book you stated must be the one after that: if you read it
before IBKR showed the sale filled or cancelled, don't start the engine, read
it again and approve to a new `-out` file.

**If IBKR shows a fraction of a share, don't round it: stop and raise it.**
`-positions` takes whole shares only, and a rounded book would halt the fresh
run on its first reading.

If the log also ends with a pending cash difference, or its last close has no
recorded cash, the same refusal says so below. The book you state answers all
of them at once, so read each one first.

A report that cannot be read, on an order the log did not release, is held
back the same way, since the tool cannot rule out a sale: it is listed with
the client order ID it gives, or, if it gives none, as `an order the report
does not name`. So is a report the tool can read whose client order ID matches
no order released before it, if the log had released a sale by then: the ID may
be cut short or have a stray space, so the report may be about that sale, and
the engine reads it the same way ([engine](engine.md), "A refused report from
IBKR, and the order it names"). It may also be about an order an earlier run
released; the tool can't tell, so check IBKR all the same. So is a Boost log that `could not be read for reports`,
because an order report is at a version this tool does not read: check IBKR's
orders, trades and holdings against everything the run released. A Boost log
whose order release, recovered decision or broker snapshot's account or
open-order rows cannot be read is not approved with that warning: it is
refused outright, book or no book (`engine: <log> cannot be read back`), since
the unreadable record could hide a retired order IBKR still lists (ADR 0026,
note of 2026-12-26, clarification of 2026-12-26). An IRA's log with an order
record it cannot read is refused outright too: see the table below,
`cannot be read back`. For either, the way on is a first run the owner
approves from the book read in IBKR.

A report on an order released as a buy before the report arrived is not listed
and needs no book, as long as the report itself says buy. If it says sell,
gives no side or spells it another way, it is held back too. A report that
arrived before its order was released is not read as that order's, buy or
sale. One refused report on a sale is left out: a status that repeats, but for
its time, one the engine had read, when the fills it read are the whole sale
and it refused none. Such a report says nothing new, and nothing
more of the sale can fill. Any other late status is still listed.

If the fills the engine read are the whole sale and it refused none, the line
ends `(the log counts all 20 of its shares as filled)`. This happens when
IBKR's first status of a sale reaches an IRA's engine after its fills. When
that is all the tool has to list, the approval is written with no stated
book, because the last close and the fills in the log already include the
sale, and the message says so:

```
CHECK IBKR FIRST: the engine refused late status report(s) from IBKR on a sale whose every share the log counts as filled:
  sale <client order ID> (20 SPY): execution.order.lifecycle <input ID>, refused: <why> (the log counts all 20 of its shares as filled)
before you start the fresh run, check in IBKR's open orders and trades (its orderRef is the ID above) that the sale filled once and nothing of it is still working; if IBKR agrees, this sale needs no stated book; if IBKR disagrees, cancel what is still working, wait until IBKR shows it filled or cancelled, and only then read the holdings and cash and approve again, to a new -out file, with that book: -positions, -cash and -currency
```

A late cancellation, or a status whose quantity or IBKR order ID disagrees,
keeps the first message, with the count on its line, and needs the book.

The message changes nothing in the approval itself. The tool
reads only the log you approve, so a report in an earlier run's log is not
named. Only the tool makes this check: the engine does not
refuse an approval written by hand without the book, so don't write one.

Take most care over the margin alarm's sale back to 98% made while the
account was **Normal**. It belongs to no incident, so the approval carries
nothing about it, and if the alarm is urgent again in the fresh run, that is
a new alarm with a sale of its own (ADR 0019, amended 2026-10-17, readings 2
and 5; ADR 0026, point 6). Two checks keep the two sales together from going
below 98%:

- The engine sizes the new sale from IBKR's holding, less every sell IBKR
  lists as working, less the shares 98% keeps. If the first sale filled, or
  is still listed, it plans only what is still left to sell, often nothing.
  If the open orders or holdings cannot be read, it sells nothing.
- The adapter compares the fresh run's first reading with the book: the last
  close with the fills recorded since, or the book you state. If IBKR's
  holdings differ, it sends the engine no IBKR snapshot, so no sale is
  sized, and the engine halts.

*Limit.* The fresh run does not count the first sale itself, as the run that
made it did. Both checks pass, and the second sale sells too much, when
IBKR's reading still shows the old holding with no working order and the
book it is compared with leaves the sale out too: **you stated a book from
before the sale filled.** (Without a stated book, the last close could leave
the sale out the same way, which is why the tool asks for one.)

The account would end below 98%, and short if the holding was above about
196% of net liquidation. So **don't start the fresh run until IBKR shows the
sale filled or cancelled**, and state the book you read after that.

### An account's first run

Approve the first run with the book it starts from,
since there is no previous log to read. Check the paper account's holdings
and total cash (`TotalCashValue`) in IBKR, then use
[`engine_account`](#reading-the-account) as above:

```
sudo -u ti-trader operator approve -first-run -state-dir /var/lib/trend-investing/engines/boost \
  -account "$(engine_account boost)" -by owner \
  -positions SPY=<shares> -cash <total cash> -currency USD \
  -out /var/lib/trend-investing/engines/boost/first-run-approval.json
```

(`-positions ""` when the account holds nothing). For an IRA, add
`-strategy momentum` (the default is `boost`), leave out `-state-dir`
(it is refused with `-strategy momentum`), use
`-account "$(engine_account trad-ira)"` and put the same instance in
`-out` (`engines/trad-ira/...`). The approval then states no rebalance in
progress in place of Boost's latch. It prints the book and the next step. The cash is IBKR's `TotalCashValue` in USD, the currency the
adapter reads IBKR's cash in: any other `-currency` is refused. A first
run has no incident to clear, so `-clear-incident` with `-first-run` is
refused too. Approve right after you read the book: the approval's time is
the book's cutoff (a trade before it is taken as in the book, one after it
as a change since), so an `-at` later than now is refused whenever a
starting book is stated. A fresh run's approval takes the same three options when you
moved shares or cash in or out since the previous run, or to clear a halt
on a run's first reading (see [restart](restart.md)): the fresh run's first
reading is then compared with the book you state, not with the previous
run's last close (ADR 0019 and ADR 0027, amended 2026-10-18), and the tool
prints that book back before the next step. A first run in paper or live
mode does not start without its approval.

The engine checks the approval against the same log when the fresh run
starts (see [restart](restart.md), "Starting a fresh run"). One more check
is new: an approval that carries the incident in force and says its sale
was **not** attempted is refused when the log records an attempt, because the
new run would otherwise try the sale a second time (ADR 0019, amended
2026-10-15). You can state a sale you made by hand. Both checks still need
to read the attempt from the log, even with `-sale-attempted` or
`-clear-incident` ([restart](restart.md), "Starting a fresh run").

The tool refuses a log it cannot read, one holding no committed record
(an abandoned start: keep it, and approve the latest run in the folder, or,
only if that latest run itself crashed, resume that run instead; with no
earlier run, approve the account's first run with `-first-run`, adding
`-strategy momentum` for an IRA), one holding
nothing past its configuration (resume that one instead), an incident to clear that is not
the one the log ended in, a log with a refused report that may be about a
sale when you state no book, and an approval file that already exists. It never
overwrites anything.

## Seeing what was recorded

`journal-query operator <log or journal> [...]` lists the kill switches, approvals and clearances
(not acknowledgements, below): the time to the second, the account, which input, what you asked for, who recorded
it and why. A refusal mark anywhere in the file withholds all of these for
every request. Each row keeps its file line and `seq`. Other cells read
`(withheld)`, except that a refused clearance reads `refused, not cleared`.
Read the lines named in the `journal` column privately in the original file
([Refused reports](journal-query.md#refused-reports)).
[Checking the switch](#checking-the-switch) shows how to read a log line
and check acceptance and the switch in force separately. Every report
refuses a file with a target-weight fill recorded as a decision or a
refusal mark beside an input the engine never marks. For example, an
unmarked file can show the following rows.

```
journal  seq  time                  account  input              action                                     by     detail
run.log  57   2026-10-17T14:30:05Z  joint    kill-switch        engaged                                    owner  news before the open
run.log  2    2026-10-21T13:00:00Z  joint    run-approved       after run-1.log, latched false; no incident  owner  -
```

An approval carrying an incident in force shows its whole scope, the
instruments then the cash components, as in `incident engine-state:joint:3 in
force, degraded on SPY;total-cash, sale attempted false`, so an account
Degraded on its cash alone reads `degraded on total-cash`. The `sale
attempted` part is Boost's alone: an IRA's approval leaves it out, and one
stating the sale attempted is refused. A first run's approval reads `first run, no
previous log` in place of `after <log>`, and any approval that states a
starting book ends with it, as in `starting book holdings SPY 147, total
cash 1000 USD` (`holdings none` when the account held nothing). Orders follow
with what they freeze: `orders <id> (SPY) (each freezing its instrument)`,
`orders <id> (every instrument frozen while one is named)` when an order's
instrument is not recorded, or `orders no record states (every instrument
frozen)` ([restart](restart.md), "An incident whose orders are unknown"). An approval an
earlier build recorded (schema version 1, which could not state a cash scope)
is read as it was recorded. Acknowledgements are not listed in this report
yet: the reporter reads them from the log, and the `.delivered` marker in the
engine's notes folder says at which sequence the engine recorded one.

`-account`, `-from`, `-to` and `-format csv|json` work as for the other
reports ([journal-query](journal-query.md)).

## What can go wrong

Look for these messages in the tool's output, the engine's private
`.refused` notes or the service journal (`journalctl -u ti-engine@<instance>`).
The service journal and the tool's errors mask account numbers as
[the receipt does](#checking-the-switch), even when the note shows them in
full. When the tool refuses, it writes nothing. Run it again once fixed.

### When you run the tool

| What you see | What the program does | What you do |
| --- | --- | --- |
| `usage: operator <kill-switch\|rebalance-cleared\|acknowledge\|approve> [flags]` or `operator: unknown command "..."` | Nothing written | Use one of the four commands |
| `flag provided but not defined: -...`, or `operator <command>: unexpected arguments [...]` | Nothing written: a misspelt flag, or a value with spaces not in quotes | Check the spelling; quote `-detail "..."` |
| `operator: -inbox is required: the engine's operator inbox, its -operator folder` | Nothing written | Add `-inbox /var/lib/trend-investing/engines/<instance>/operator` |
| `operator: the inbox: stat ...: no such file or directory` | Nothing written: the inbox folder does not exist (the provisioner creates it on the server, so a path typed wrongly, or a folder removed by mistake) | Check the path against `/var/lib/trend-investing/engines/<instance>/operator`; if it is gone, create it as "The operator inbox" says |
| `operator: the inbox <inbox> belongs to user <n>, the user that writes the owner's instructions, but this tool runs as user <m>: run it as the inbox's owner, ``sudo -u ti-operator operator ...`` on the server` | Nothing written: you ran it as yourself, as root or as `ti-trader`, not as the inbox's owner | Run it again with `sudo -u ti-operator operator ...`. If the folder belongs to the wrong user, fix it as "Who can write an instruction" says (`sudo chown ti-operator:ti-trader <inbox>`). `operator approve` writes no instruction and is run as `ti-trader` |
| `operator: write into <inbox>: ... permission denied` (or `make <file> readable by the engine's group`, `write`, `flush`, `install`) | Nothing written, or a file the engine cannot read (it then stops the run naming it) | Check you ran it as `ti-operator`, the folder's owner and mode (`ti-operator:ti-trader`, `0750`), and that the disk is not full |
| `operator: <file> already holds a record, which is never overwritten (ADR 0018); its name is the record's stated time, to the second, and its kind. It may be this same instruction, published by an earlier run whose flush failed: check it, the inbox and the run's durable log, and do not record it again if it is this same instruction. Only for a different instruction, run it again with -at a later second than ...` | Nothing written: a record of that kind with that stated time is already in the inbox. It may be this very instruction, which an earlier run published before its flush failed or it was interrupted. Running it again with the same `-at` names the same file and is refused again | First read the file already there, and look in the inbox and the run's durable log for its input. If it is the instruction you meant, do not record it again: a second record would be a second instruction. Only if it is a different instruction, run it again with `-at` a later second than the one refused that no record of that kind in the inbox states, or without `-at` once that second has passed |
| `operator: flush the inbox <inbox>, so the record's name survives a power loss: ...; the record is at <file> and may already be published to the engine: check the inbox and the run's durable log ... before recording it again` | The whole file is already at its name in the inbox, where the engine may take it, but the folder could not be flushed to disk | Check the disk. Do not record it again until you have checked the inbox for the file and the run's durable log and engine output for its input ([after the tool has written it](#after-the-tool-has-written-it)); a second record would be a second instruction. For a switch, [check acceptance](#checking-the-switch) |
| `operator: -state must be engaged or released, not "...": the switch is stated, never assumed` | Nothing written | Run it again with `-state engaged` or `-state released` |
| `operator: -at must be an RFC 3339 time: ...` | Nothing written | Give a time like `2026-10-17T14:30:05Z`, or leave `-at` out |
| `operator: invalid kill switch payload: account id is required` (or `operator is required`, `detail is required`) | Nothing written. A value is missing or empty | Check the [installed account](#reading-the-account), `-by` and `-detail`. If you need orders stopped, [stop the adapter first](#checking-the-switch) |
| `operator: invalid rebalance cleared payload: decision id is required ...`, `client order ids are required ...`, `client order id <n> is empty`, or `client order id must be strictly ascending; "x" follows "x"` | Nothing written: `-decision` or `-orders` missing, an empty name between commas, or an order named twice | Name the decision and each open order once (`journal-query orders`) |
| `operator: invalid alert acknowledged payload: account id is required` (or `alert key is required`, `acknowledged by is required`) | Nothing written | Add `-account`, `-alert` or `-by` |
| `operator: -account "..." is not the account the alert key ends with "..." (the part after the last @)` (`acknowledge`) | Nothing written: `-account` is not the IBKR account ID the key ends with (an instance or strategy name such as `joint` or `trad-ira`, say) | [Acknowledge again](#acknowledging-an-alert) with the whole key and `-account` taken from the [installed account](#reading-the-account), which must equal `${key##*@}` |
| `operator: -alert must hold no newline: ...` | Nothing written (spaces around the key are trimmed, a line break inside it is refused) | Copy the full key again (read on the server when the phone shows `[redacted]`), in single quotes, on one line |
| `operator: -log is required: the previous run's durable log (or -first-run for an account's first run)` or `operator: -out is required: where to write the approval` (`approve`) | Nothing written | Name the previous run's log with `-log`, or, for the account's first run (no previous log), add `-first-run` with `-positions`, `-cash` and `-currency`; and name where to write the approval with `-out` |
| `operator: -first-run approves an account's first run, which has no previous log: leave out -log`, `... which has no incident to clear: leave out -clear-incident`, `... which no earlier run left an order for: leave out -never-sent`, or `... which has no incident whose sale to state: leave out -sale-attempted` (`approve`) | Nothing written | Run it again for the first run with only `-account`, `-by`, `-positions`, `-cash`, `-currency` and `-out`, plus `-state-dir /var/lib/trend-investing/engines/boost` for Boost (with `-out` directly in it), and `-strategy momentum` for an IRA |
| `operator: -state-dir is required for a Boost first run`, `operator: -state-dir is for a Boost first run; leave it out with -strategy momentum`, `operator: -state-dir names a Boost first run's state directory; a fresh run's is the folder of -log: leave it out`, `operator: cannot name the engine's state directory: ...`, `operator: -out ... is not written in -state-dir ...`, or `... quarantine holds ..., set aside, so no Boost start goes on ...` (`approve`) | Nothing written | Give `-state-dir /var/lib/trend-investing/engines/boost` for a Boost first run only, with `-out` a name directly in it (such as `/var/lib/trend-investing/engines/boost/first-run-approval.json`), and every `-log` in full; for a log in quarantine follow [A log set aside in quarantine](restart.md#a-log-set-aside-in-quarantine) |
| `operator: -strategy names a first run's strategy; a fresh run's is read from -log`, or `operator: -strategy "...": the configuration's strategy_id is boost or momentum` (`approve`) | Nothing written | Leave `-strategy` out with `-log`; with `-first-run`, give `boost` or `momentum` |
| `operator: -<positions, cash or currency> is required: a starting book states the holdings (-positions, empty when none), the total cash (-cash) and its currency (-currency) checked in IBKR` | Nothing written: a starting book is all three or none | Read the holdings and `TotalCashValue` in IBKR and give all three |
| `operator: -positions "...": "..." is not SYM=shares, a whole number of shares`, `... names <SYM> twice`, or `operator: -cash "..." is not an amount of cash` | Nothing written | Write holdings as `SPY=100` (several as `SPY=100,QQQ=5`), whole shares, each symbol once, and cash as a plain number |
| `operator: starting book position <SYM> states a zero quantity; an instrument not held is left out` (`approve`) | Nothing written: a holding of zero shares is stated by leaving the instrument out | Leave that instrument out of `-positions` (`-positions ""` when nothing is held) |
| `operator: -currency "...": the adapter reads IBKR's cash in USD, so state IBKR's USD TotalCashValue with -currency USD` | Nothing written: a book in another currency could never match the adapter's reading | State the USD figure with `-currency USD` |
| `operator: -at <time> is later than now: a starting book's approval time is its cutoff, so approve right after reading the book in IBKR, leaving out -at` | Nothing written | Leave `-at` out and approve right after you read the book |
| `operator: open the previous log: ...` or `operator: <log> cannot be read as a durable log (docs/runbooks/durable-log.md): ...` | Nothing written | Check the path; a damaged log follows `docs/runbooks/durable-log.md`, "A log that cannot be read" |
| `operator: <log> holds no committed record: ... an abandoned start with nothing to resume or approve ...` | Nothing written: the log holds only its header, left by a fresh run that crashed before its first record or a resume that crashed before its first copy, and the engine skips it when finding the latest run | Keep the log as evidence. Start the fresh run again with `-approval` naming the latest run in the folder (approve that one); only if that latest run itself crashed, resume that run instead. If no earlier run holds a record, approve the account's first run with `operator approve -first-run` (with `-strategy momentum` for an IRA) ([durable log runbook](../runbooks/durable-log.md)) |
| `operator: no approval is written from <log>: its engine refused account.broker.snapshot <id>` (or `account.reconciliation <id>`) `..., which stopped that run for a person ...`; or `... its engine counted account.broker.snapshot <id> and then failed ...` (a processing failure: the engine counted the reading, then failed); or `... it holds strategy.input.refused record <id>, which cannot be verified against its own group's input ...` (any mark the engine's rule cannot validate, wherever it stands and whatever it names, so whether the engine refused or counted the input is unknown) (`approve -log`, Boost or an IRA) | Nothing written, with or without a stated book: the refused or failed reading may show what the log cannot, and an unverifiable mark leaves unknown what the engine did | Stop for a person: keep the engine and adapter stopped, and keep the log and the adapter's pending input unchanged. There is no built route on from this log yet ([restart](restart.md), "When the engine refuses a broker snapshot or reconciliation"). Do not quarantine the log or approve a first run |
| `operator: <log> holds nothing past its configuration: its start was cut short, so resume it ...` | Nothing written | Resume that run with `-resume` ([restart](restart.md)) |
| `restart: <log> records no incident, so there is none to clear: it ended normal`, or `restart: <log> ended <state> in incident <id>, so that is the incident to clear, not <id>` | Nothing written: `-clear-incident` names an incident the log did not end in | Leave `-clear-incident` out, or copy the incident ID from the tool's own output without it |
| `operator: -sale-attempted states a sale made by hand, so state the book after it: -positions, -cash and -currency, read in IBKR once the sale has filled` (`approve`) | Nothing written: the flag states a hand sale, and the book after it is what the fresh run checks | Sell by hand first, read the book in IBKR once the sale has filled, and give all three with the flag; if you did not sell, leave the flag out |
| `restart: -sale-attempted states the sale of an incident left in force, and -clear-incident leaves none in force: use one or the other`, `restart: <log> records no incident, so there is no sale to state as attempted: it ended normal`, or `restart: <log> already records an attempt of incident <id>'s one sale back to 98%, so the approval carries it attempted without -sale-attempted` (`approve`) | Nothing written: no incident is left in force whose sale the log lacks | Leave `-sale-attempted` out (the tool then carries a recorded attempt itself), or drop `-clear-incident` |
| `restart: <log> ends with a cash difference pending a reading of IBKR's statement and not yet decided: reconciliation <id> (input <input>) found <amount> USD; ...` (`approve`) | Nothing written: a fresh run starts with no pending cash difference, so the one the log holds would be forgotten (ADR 0019, amended 2026-10-21). The engine refuses such an approval at its start too | If the engine is still running, leave it running until the reconciliation settles the difference (usually the next morning after the Flex reader has covered the day), then stop it and approve. If it crashed, resume it and wait the same way. If you stopped it, its log can no longer settle anything: when the difference is a transfer you made, check the account in IBKR after the transfer and approve again with `-positions`, `-cash` and `-currency`. The book you state replaces the pending difference, which is then no longer tracked, so never state one to get past a difference you can't explain: follow [reconciliation](reconciliation.md) first |
| `restart: <log> holds a reconciliation group that does not read whole: <id>: <check>; stating the starting book does not get round it: ...` (`approve`) | Nothing written, with or without `-positions`, `-cash` and `-currency`: a reconciliation in the log has no result of its own or more than one, a reconciliation result names no causing input in the log or carries another ID or input than its group gives it (`reconciliation-result:<account>:<input>`, and for a settlement that ID, `:pending-cash:` and the pending input) or, as a reconciliation's own result, another reconciliation ID than the reading's, or stands in the group of an input that is neither a reconciliation nor a broker snapshot; or, in a broker snapshot's group, its own result is named neither `snapshot-cash:` nor `close-snapshot:` and the snapshot's ID, is pending, or the group holds both; or a `snapshot-cash:` result's snapshot states settled cash or is not a cash snapshot; or a `close-snapshot:` group holds a settlement, or a pending cash settlement names no open, earlier difference in that log, settles it other than `explained` or `unexplained`, stands in the pending's own group or after its group's own result, or comes from a reading not later than the difference's first reading, or a repeated difference names no open first reading or is not settled together with it in one group; or the input under the latest broker snapshot's paired ID (`<x>:account.reconciliation`) is not an `account.reconciliation` (ADR 0019, note of 2026-12-25). The engine refuses a fresh start past the same log. | Stop for a person: keep the log and the adapter's pending input unchanged and open an issue with the log ([restart](restart.md), "Starting a fresh run"). |
| `restart: <log> holds reconciliation result <id>: its account_id <a> is not the account <b> the approval names: check the -account value first; ...` (`approve`) | Nothing written, with or without `-positions`, `-cash` and `-currency`: a reconciliation result in the log names another account than the `-account` the approval is for. For a Boost log that account is the one you typed, so the likely cause is a mistyped `-account` (ADR 0019, note of 2026-12-25). | Check the `-account` value first and run `approve` again with the right one. If it already names this log's account, the log's group is broken: stop for a person, keep the log and the adapter's pending input unchanged and open an issue with the log ([restart](restart.md), "Starting a fresh run"). |
| `operator: no approval is written without a stated book: <log> may hold a sale its last close does not show`, then `CHECK IBKR FIRST: ...` (`approve`) | Nothing written: the engine refused a report from IBKR that is, or may be, about a sale, or the log's order records cannot be read to tell, so a fresh run could sell the same shares again | Find the order in IBKR, cancel what is still working and wait until IBKR shows it filled or cancelled. Then read the holdings and cash and run it again with `-positions`, `-cash` and `-currency`, even if nothing sold. If IBKR shows a fraction of a share, don't round it: stop and raise it. See "A refused report on a sale" above |
| `restart: the approval is refused` followed, on the next line, by `invalid operator run approved payload: account id is required` (or `approved by is required`, one line each when both are missing); for a first run, one line: `operator: invalid operator run approved payload: account id is required` (or `approved by is required`) (`approve`) | Nothing written: `-account` or `-by` missing | Add `-account` or `-by` |
| `engine: the sale attempt in <log> cannot be read back` or `<log> marks its retirement as refused` | The incident sale or settlement depends on a damaged mark, or the settlement contradicts a recorded refusal. Approval and start both stop. | Keep the log and settlement file unchanged. Check the order and trades at IBKR and open an issue. See [engine](engine.md), "A report counted before the engine failed". |
| `restart: <file> line <n> is not a settlement as the adapter writes one: it states "<key>" twice` (`operator approve -never-sent`) | The tool writes no approval. The repeated key makes the evidence ambiguous, so the sale stays attempted. | Keep the file as it is. Do not edit or delete it or rerun `settle-ended-run`, which can discard one of the values. Investigate the order and executions at IBKR, then approve without `-never-sent`. Open an issue with the file and the log. |
| `... settlement nesting exceeds 3 levels` (`approve -never-sent`) | The file contains objects or arrays nested more deeply than the adapter writes. The tool writes no approval. | Follow the same steps as for a repeated key above. |
| `restart: the adapter's settlement of order <id> as never sent is refused: <log> does not bear it out: ...`, `restart: the adapter's settlement of order <id> as never sent names input <input>, but in <log> input <other> released it ...`, or `restart: <file> line <n> is not a settlement as the adapter writes one: ...` for other line errors (`approve -never-sent`) | Nothing written: a settlement retires a sale only when the log bears it out, since a sale that was sent must never be tried again | Do not edit the file. Check IBKR for the order named: if IBKR shows it, it was sent, so, with the adapter stopped, mark it sent (`sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE ID --sent --reason "what IBKR shows"`) and run `settle-ended-run` again, which withdraws its line; otherwise check that `-log` is the run `settle-ended-run` was given, and run that command again. A file with a torn last line is repaired by running `settle-ended-run` again ([re-delivery](redelivery.md)) |
| `restart: the adapter's settlement of order <id> as never sent names run <run>, but <log> is the log of run <other> ...` (`approve -never-sent`) | Nothing written: the settlement is of another run's release, so it cannot show this log's order was never sent | Do not edit or delete the file: it is evidence. Running `settle-ended-run` again does not repair it, since the command keeps a line the log still bears out without comparing its run. Check that `-log` is the run `settle-ended-run` was given and that the file is the one it wrote for that run; if you gave the wrong one, approve again with the right pair. If they are the right pair and it still refuses, check IBKR for the order named and approve without `-never-sent`: the sale then stays attempted, so the fresh run does not try it again. Open an issue with the file and the log |
| `engine: the sale attempt in <log> cannot be read back: broker snapshot <input> may list order(s) <ids>, released before it, but the open-order listing ...` (`approve`, with or without `-never-sent`) | Nothing written: a listing recorded after the incident's sale was released cannot show which orders it holds, so the sale may have reached IBKR and no approval can state it never sent | Keep the adapter and engine stopped and leave the log, pending input and any `.never-sent` file in place. Check IBKR's open orders, order history and executions by orderRef for each order named, and open an issue that describes the refusal without the log, account data or what IBKR shows, which stay private (the repository is public). No flag gets past it; the only way on is a first run the owner approves from the book read in IBKR ([restart](restart.md#a-listing-that-could-name-the-sale)) |
| `engine: decode <id> in <log>: ...`, or `engine: <id> in <log>: ...` naming what is invalid in a decision, reconciliation-result, engine-state, order, withheld-sale or broker snapshot record (a `snapshot-cash:` result's snapshot that does not validate at its recorded version), or saying the last decision `states no boost latched_after` (`approve`; the engine's own check of an approval says the same) | Nothing written: a record the approval depends on cannot be read | Treat the log as damaged: `docs/runbooks/durable-log.md` |
| `engine: <id> in <log> is at schema version <n>, not one of [...] this build reads (ADR 0015)` (`approve`) | Nothing written: another build recorded a decision, kill switch, reconciliation, engine-state, order or withheld-sale record the approval is read from, and this build cannot know what it states | Use the `operator` of the build that wrote the log, or a newer one. A reconciliation reading (`...:account.reconciliation`) is the adapter's record: if the adapter was newer than the engine, use the `operator` of the engine build that matches that adapter. The engine you start next reads the approval, so it must not be older than the `operator` that wrote it: `ti-release` keeps the two on one build ([server](server.md), "Installing a release") |
| `engine: <log> cannot be read back: <id> records an approval acceptance but the configuration does not establish Momentum (ADR 0027)` (`approve`; the engine's own check of an approval says the same) | Nothing written: the log records an approval acceptance, which only a Momentum run makes, but its configuration does not name Momentum | Keep the log unchanged and open an issue. See [restart](restart.md), "Starting a fresh run". |
| `engine: the rebalance in progress of <log> cannot be read back: ...` (`approve`, an IRA's log) | Nothing written: a record the IRA's rebalance in progress is read from cannot be read, or the run refused its only approval and accepted none, so the state in force is not that log's | For a refused approval: move the log, unchanged, into the quarantine folder beside it (`docs/runbooks/durable-log.md`, "An unrecoverable log"), then approve the run before it (the message names it when the refused approval reads as this account's, else the latest run left in the folder), or, after an account's first run, start again with `operator approve -first-run -strategy momentum`. When it says `it ends with orders of two rebalances not terminal`, the log may be sound: first look in the reporter's alerts for a "venue report not read" on the last sale of the earlier rebalance whose reason is that the buys could not be planned. If there is one, the engine counted that sale and then marked it as refused: follow [engine](engine.md), "A report counted before the engine failed". Otherwise treat the log as damaged: `docs/runbooks/durable-log.md` |
| `engine: <log> is not a momentum run's log: its configuration names strategy "...", so it is not this IRA's run` (the engine's refusal of an IRA approval at its start) | The run does not start: the latest log in the IRA's folder is another strategy's | If the log does not belong in this folder, move it, unchanged, into the quarantine folder beside it (`docs/runbooks/durable-log.md`, "An unrecoverable log"), then write the approval from the IRA's own latest log |
| `engine: <log> is the run of "...", not of "..."` (`approve`, an IRA's log) | Nothing written: `-account` is not the account that log ran for | Check the [installed account](#reading-the-account) and the log path against the intended instance |
| `operator: <file> already exists; an approval is evidence and is never overwritten (ADR 0018)` | Nothing written; the file already there keeps its contents | Choose a new `-out` name |
| `operator: create the approval: ... permission denied` (or `write the approval`, `flush the approval`) | Nothing written: the user you ran it as cannot write that folder, or the disk failed. The approval is written under a temporary name and given its own name only once it is whole and flushed, so a failure leaves no file at `-out` | Run `approve` as `sudo -u ti-trader`, with `-out` in the account's engine folder; check the disk is not full |
| `operator: flush <folder>, so the approval's name survives a power loss: ...; the approval is already written at <file>: check the disk before starting a run with it` | The whole approval is at `-out`, but its folder could not be flushed to disk. The tool still prints what the approval states (the book, a kill switch left engaged, the steps of a restart, refused reports) before this error, and exits with a failure | Check the disk. Read and act on what it printed, as for a written approval. The approval is whole; a second `approve` to the same `-out` is refused |
| The approval prints `the kill switch was engaged when it ended; a fresh run starts with it released ...` | The approval is written; the fresh run will start with the switch off | Use [the account's command](states-and-kill-switch.md#the-kill-switch) before starting the engine |

### When you retire an order

These are what `relay.py retire` prints after `refused:`; it records
nothing when it refuses.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `refused: only the owner retires an order, as the user that owns the adapter's files ...` | Nothing recorded: you ran it as root or as a user that does not own the adapter's pending file | Run it again as `sudo -u ti-trader python3 adapter/ibkr/relay.py retire ...` |
| `refused: --by must name the owner retiring the order ...` or `refused: a reason is required: it is journalled with the retirement` | Nothing recorded | Give `--by <your name>` and a `--reason` that says what was wrong and what you changed |
| `refused: the adapter holds the pending file ...; stop it first` | Nothing recorded: an adapter is running (or hung) | Stop the adapter, then run it again |
| `refused: no input awaits its reply in ..., so no order is stopped` or `refused: the adapter has recorded no refused order for the input awaiting its reply ...` | Nothing recorded: the adapter is not stopped at an order | Nothing to retire. Check the adapter's last stop message |
| `refused: the adapter is refusing order <id> (...), not <id>` | Nothing recorded: a typo | Run it again with the client order ID it names |
| `refused: order <id> is marked ...: it was handed over or settled already` | Nothing recorded: the order may be at IBKR | Settle it as [re-delivery](redelivery.md) says, never by retiring it |
| `refused: the adapter refused order <id> for a reason that is not a shape IBKR can never accept (...)` | Nothing recorded: the stop has another cause, which will clear once fixed | Fix that cause (the reason is quoted) and start the adapter again; if the order must never go out, settle it with `resolve --never-sent` ([re-delivery](redelivery.md)) |

### After the tool has written it

| What you see | What the program does | What you do |
| --- | --- | --- |
| `engine: operator record <file>: ID <id> conflicts with the input in <log> at sequence <n>` | The run stops. The file is still pending and has no note. | Stop the adapter, check the original instruction and follow [the inbox steps](#the-operator-inbox) before restarting. |
| No `.delivered` marker for the file in the engine's notes folder | The file may still be waiting for the next adapter input, or the engine may have refused it or failed to write the marker | Check the engine's output and notes for the file name and the durable log for the input. If you cannot confirm the switch, [stop the adapter first](#checking-the-switch) |
| `.delivered` marker in the notes folder and no `.refused` note | The engine journalled the instruction. It can still have refused it and failed to write the note | Check for `engine: refused operator record <file>` in the engine's output. For a switch, [check which one is in force](#checking-the-switch) |
| `.delivered` and a `.refused` note saying `kill switch for account "..."; this gate is "<account>"` | Recorded with no effect. The account differs from the running engine's | Follow [Checking the switch](#checking-the-switch). Check the instance and its installed configuration against the run before using [the command above](#the-kill-switch) again |
| `.refused`: `kill switch <id> states <time>, earlier than <id>, already applied ...` | Recorded with no effect: backdated with `-at` before a kill switch already applied | Record it again with the current time |
| `.refused`: `... states <time>, later than now (...) by more than the 5m0s the clocks may differ ...` | Never recorded: any instruction more than five minutes ahead of the engine's clock | Record it again with the current time |
| `engine: operator record <file> cannot be decoded (operator: decode the operator record: ...)` (or `... record (it claims <id>): ...`), `... duplicate field ...`, `... unknown field ... (field names are case-sensitive)`, `... payload: ...`, `... has more after the record ...`, `... is not the record its payload makes ... edited or damaged ...`, or an unknown type or schema version, on the engine's output | No note; the run stops at that file: it was edited or damaged, or written by another build, and could repeat or contradict a recorded instruction | Stop the adapter and keep the file. Compare it with the log as for [two files that disagree](#the-operator-inbox), then move it out of the inbox unchanged and record the instruction again with the tool if you still mean it; never edit inbox files. Then restart as the row below for a record the engine cannot read says |
| `.refused`: `acknowledgement ... is for account "..."; this run decides "<account>"` | Recorded with no effect; the alert keeps repeating | [Acknowledge again](#acknowledging-an-alert) with the whole key and the installed account matching the part after the last `@` |
| The alert keeps repeating after a delivered acknowledgement with no `.refused` note | The account or key may be wrong | Check the engine output for a refusal and verify the full key against the live incident. If the phone shows `[redacted]`, [find the full key on the server](alerts-and-dashboard.md#account-numbers-on-the-phone). [Acknowledge again](#acknowledging-an-alert) if wrong |
| `.refused`: `... names orders [...], but the orders not terminal are [...]`, `names <id>, but the rebalance in progress is <id>`, or `no rebalance is in progress ...` | Recorded with no effect | Clear again naming exactly the decision and orders the note lists |
| `.refused`: `targetweight: clearance <id> names order <id>, which is not an order this run released that the venue has not ruled on; Boost clears only an order the adapter never sent`, or `... which the venue has already named as order <n> ...`, or `... which decision <id> did not release`, or `... is for account "..."` | A clearance sent to the Boost engine that it will not read: the order is not one awaiting IBKR's word (already ruled on, in dry-run none is ever listed), IBKR has named it so it was sent, another decision released it, or the account is wrong. Recorded with no effect | Check with `journal-query orders` and IBKR's app which orders are open. Clear again naming exactly the decision that released the order and an order the adapter never sent; if IBKR has named it, do not clear it, wait for its verdict |
| `engine: operator record <file> was not delivered, so it stays in the inbox and is delivered at the next start: ...` on the engine's output, or, for the ceiling, `engine: operator record <file> was not delivered, so it stays in the inbox and the run stops; it caused more decisions than one input may (the emission ceiling), so a later run may stop on it again: ...` | No note; the run stops: the log is full (the most records a run holds), which the first text says, or the instruction caused more decisions than one input may (the emission ceiling, ADR 0017), which the second says; the text after the colon names the cause either way | For a full log, start a fresh run ([restart](restart.md)); the instruction is recorded first. For the ceiling, the file is still pending, so the next run, resumed or fresh, may attempt it again before an adapter input, with no promise that it is delivered: it may stop the same way (what it causes depends on the run's state), and a resumed run may refuse the adapter's stale sequence first. Stop the adapter and keep the file: as root, move it out of the inbox unchanged into `operator-old`, as the row for a refusal whose note was not written shows, and open an issue. Then follow [engine](engine.md), the `was given sequence N and not recorded` row, and record the instruction again only once the issue is settled. A Flex input that stops on the ceiling says `engine: Flex input <id> was not delivered and the run stops; it caused more decisions than one input may (the emission ceiling), so a later run may stop on it again: ...`: stop the adapter and open an issue, but leave the Flex reader's files where they are: the cash ledger, the costs ledger (`costs.jsonl`) and the reader's status file (they are not inbox records, so they are never moved into `operator-old`). |
| `engine: recording failed, so the run stops; recover the log to see where it ends: ...` on the engine's output | No note; the run stops: the disk failed while a record was written or flushed. When it was an operator record or a Flex input, the text after the colon begins `operator record <file>:` or `Flex input <id>:` | Recover the log to see where it ends ([restart](restart.md#resuming-after-a-crash)) |
| `engine: list the operator inbox <inbox>, so a kill switch in it could wait unread: ...`, `engine: read the operator record <file>, which could be a kill switch, so the run cannot decide with it unread: ...` or `engine: list the engine's operator notes <folder>, which say which records are settled, so the inbox cannot be read safely: ...` | The run stops with that error: it may be a kill switch, so nothing is decided with it unread. Files before it may have been recorded first | Fix the folder's or the file's owner or mode (`ti-operator:ti-trader`, `0750` for the folder, `0440` for a record, though one an earlier tool wrote `0640` is still read; the notes folder is the engine's, `0700`). If the error ends `nothing was recorded in this exchange`, resume the run ([restart](restart.md)). If it says `recorded through sequence`, earlier instructions took the sequence the adapter's pending input names, so its retry would be out of order: preserve the adapter's [pending file and outbox](redelivery.md), keep the adapter stopped, and investigate as for [two inputs that share an ID](engine.md#when-two-inputs-share-an-id), step 3 |
| `engine: note the refusal of <file> at <note>: ...` | The record was refused (no effect), but its note was not written, so an unjournalled file could be read again at the next start | Check the disk and the notes folder (the engine's own, `0700`). Stop the adapter, then the engine, first: while the run is up, moving a file it settled stops the run ([When a settled record fails its check](#when-a-settled-record-fails-its-check)). As root, move the record out of the inbox before the next start (`sudo mkdir -p /var/lib/trend-investing/engines/<instance>/operator-old && sudo mv /var/lib/trend-investing/engines/<instance>/operator/<file> /var/lib/trend-investing/engines/<instance>/operator-old/`, where `<instance>` is the engine instance, the name of its configuration file (`boost`, `trad-ira` or `roth-ira`), and `<file>` is the file the error names; `operator-old` sits beside the inbox, as in the upgrade step above): one refused for a time more than five minutes ahead would be delivered once that time has passed. Record the instruction again with the current time if you still mean it |
| `engine: the settled operator record <file> changed since it settled (recorded sha256:<a>, now sha256:<b>) ...` (or `now <n> bytes, settled with <m>, not hashed` when its size changed) | The run stops before anything in that scan is delivered: a file this run delivered or refused was edited. The change is never decoded or applied | If you meant it, record it again with the tool and [check which switch is in force](#checking-the-switch). Then stop the adapter and the engine, move the record into `operator-old` first and its notes only after, as [When a settled record fails its check](#when-a-settled-record-fails-its-check) says; resume the run |
| `engine: the settled operator record <file> is missing (recorded sha256:<a>, now: missing) ...` | The run stops before anything in that scan is delivered: a file this run delivered or refused was removed or renamed while the engine ran | Stop the adapter and the engine and [check which switch is in force](#checking-the-switch). If the file was renamed within the inbox, move that file into `operator-old` first; then move its notes, as [When a settled record fails its check](#when-a-settled-record-fails-its-check) says; resume the run |
| `engine: the settled operator record <file> is no longer a regular file (<type>) (recorded sha256:<a>, now: not hashed) ...` | The run stops before anything in that scan is delivered: a file this run delivered or refused was replaced by a link, a directory, a named pipe or another entry that is not a regular file. The engine does not follow or read it | Stop the adapter and the engine and [check which switch is in force](#checking-the-switch). Move the entry itself (not a link's target) into `operator-old` first and its notes only after, as [When a settled record fails its check](#when-a-settled-record-fails-its-check) says; resume the run |
| `engine: the settled operator record <file> cannot be re-read to check it (...) (recorded sha256:<a>, now: unreadable) ...` | The run stops before anything in that scan is delivered: a file this run delivered or refused can no longer be read | Stop the adapter and the engine. Give it back its owner and mode without changing its bytes (`ti-operator:ti-trader`, `0440`). Nothing checks it again, so run `sudo sha256sum <file>` and compare it with the recorded hash; if it differs or the file still cannot be read, move the record first and its notes after, as [When a settled record fails its check](#when-a-settled-record-fails-its-check) says; resume the run |
| `engine: mark <file> delivered at ...: ...` | The instruction is in the log, but its marker could not be written | Check the disk; the log entry stands, and the engine does not record it twice |
| The engine will not start: `engine: the operator inbox: ...` or `... is not a directory` | Nothing runs | The provisioner creates the folder and the engine's service file passes it as `-operator`: recreate it as "The operator inbox" says, or run `sudo deploy/provision.sh services` again. On a host the provisioner did not set up, correct the `-operator` path you pass |
| The engine will not start: `engine: the operator inbox <inbox> is mode <m>, writable by its group or by others; the provisioner creates it 0750` | Nothing runs: a kill switch could be written by anyone who can write the folder | `sudo chmod 0750 <inbox>` |
| The engine will not start: `engine: the operator inbox <inbox> is owned by root`, or `... is owned by the engine's own user (<n>), which could then write its own instructions`, or `engine: the engine runs as root, which can write any operator inbox ...` | Nothing runs: the owner of the inbox must be a user the engine does not run as, and the engine must not run as root | `sudo chown ti-operator:ti-trader <inbox>`; run the engine as `ti-trader` |
| The engine will not start: `engine: cannot tell who owns the operator inbox <inbox> ...`, or `engine: the engine's groups, to check it can read the operator inbox ...` | Nothing runs: the owner or the engine's groups could not be read | Check the folder and the engine's user (`id ti-trader`); then start again |
| The engine will not start: `engine: the operator inbox <inbox> is mode <m>, readable by others ...`, or `engine: the engine's user cannot list and read the operator inbox <inbox> ...`, or `engine: the engine cannot list the operator inbox ...`, or `engine: the engine cannot read the operator record <file> in <inbox> ...` | Nothing runs: the records are read only through the inbox's group, and a kill switch must not wait unread | `sudo chgrp ti-trader <inbox>` and `sudo chmod 0750 <inbox>`; for a record, `sudo chown ti-operator:ti-trader <file>` and `sudo chmod 0440 <file>`; then start again |
| The engine will not start: `engine: the operator inbox <inbox> holds <file>, a marker an earlier layout wrote there (or a forged one) ...` | Nothing runs: an earlier build wrote `.delivered` and `.refused` markers in the inbox, and this build does not read them, so the record each names could be read again | Move every file that has a marker out of the inbox, with its markers, into `operator-old` beside it, as "Upgrading from a build that wrote its notes into the inbox" says; then start again |
| The engine will not start: `engine: the engine's operator notes <folder> is mode <m>, writable by its group or by others`, or `... is not a directory`, or `... is not the engine's own (owner <n>, the engine runs as <m>)`, or `engine: the engine cannot list and read its operator notes <folder> ...`, or `engine: create the engine's operator notes ...`, or `engine: the engine's operator notes: ...` | Nothing runs: a forged note could silence your kill switch | For the engine's own folder in the wrong mode, `sudo chmod 0700 <folder>`. Otherwise move the folder aside; the engine creates it again. Move aside only a folder whose records are all in a log still in the log folder (the log, not the notes, stops an instruction being recorded twice); a record whose log you quarantined earlier would be recorded again, so move those records out of the inbox first |
| You record the switch while the engine is stopped | The engine records it before its first input from the adapter after it starts | Nothing more |
| The engine is restarted fresh while the switch was on | The fresh run starts with the switch off; `operator approve` warns you | Record the switch again before starting it |
| A Boost order refused under the switch, after you release it | Planned again at the next close, for the difference to Boost's target | Nothing; check the next close's release with `journal-query` |
| An order is already working at IBKR when you engage the switch | The switch stops only new orders from this program; it does not cancel anything at IBKR | Cancel it in IBKR's own app. Stopping the Gateway is not a cancel: an order the engine released goes out once the Gateway is back the same day, more than 5 minutes before that session's close (from then on the adapter retires the order: [order lifecycle](order-lifecycle.md), "An order IBKR can never accept") |

## What backs this

ADR 0026, points 3 and 5 (the kill switch and the rebalance in progress as
recorded inputs); ADR 0019, amended 2026-09-24, "Alerting" (an alert
"repeats at a fixed interval until the owner acknowledges it.
Acknowledgement is recorded"); ADR 0027 and its amendment of 2026-10-17 (the durable log,
the fresh-run approval); ADR 0019, amended 2026-10-15 (one sale per
incident); ADR 0015 (each new input type is versioned: `operator.rebalance.cleared`
is version 1).

Tests: `TestTheKillSwitchIsRecordedInTheInbox`,
`TestTheClearanceIsRecordedInTheInbox`,
`TestTheAcknowledgementIsRecordedInTheInbox`,
`TestAnInputTheToolCannotRecordIsRefused`,
`TestTheApprovalStatesWhatThePreviousLogEndsIn`,
`TestTheApprovalReadsTheAdaptersSettlementOfANeverSentSale`,
`TestTheAdaptersSettlementLineIsOneTheApprovalReads`,
`TestTheApprovalWarnsOfAKillSwitchLeftEngaged`,
`TestTheApprovalWarnsOfTheSwitchThisAccountLeftEngaged`,
`TestAFreshRunIsNotApprovedBlindToARefusedSale`,
`TestARefusedSaleHidesNoOtherRefusal`,
`TestTheApprovalNamesARefusedReportOnASale`,
`TestTheApprovalNamesAFillPastItsSharesTheEngineRefused`,
`TestARepeatedStatusOfASaleFilledInFullIsNotNamed`,
`TestALateStatusOfASaleFilledInFullSaysTheLogCountsIt`,
`TestAnIRAsRefusedReportIsReadByItsOwnRule`,
`TestACancellationOnlyTheGateRefusedNeedsTheBook`,
`TestTheApprovalSaysWhenItCannotReadTheSalesReports`,
`TestAFreshRunSizesAnUrgentSaleFromWhatIBKRShowsOfTheRefusedOne`,
`TestTheRunThatSoldStillCountsTheRefusedSale`,
`TestTheInboxAndApprovalDirectoriesAreFlushed`,
`TestEachClearedOrderIDIsTrimmed`,
`TestARecordTheEngineCouldNotReadIsRefused`,
`TestARecordIsReadableThroughTheInboxsGroup` (`cmd/operator`, what the
tool records); `TestTheOperatorsKillSwitchStopsAndReleasesOrders`,
`TestAnOperatorInputIsDeliveredOnce`, `TestOperatorID`,
`TestHistoricalOperatorCopyConflictsWithCurrentAdapter`,
`TestAnOperatorRecordTheEngineRefusesIsNoted`,
`TestALogFailureWhileDeliveringAnOperatorRecordLeavesItForTheNextStart`,
`TestADeliveredRecordIsMarkedSoAMovedLogCannotRedeliverIt`,
`TestAKillSwitchOlderThanTheOneInForceIsRefused`,
`TestADeliveredRecordIsNotReadAgain`,
`TestARefusedInputAfterOperatorInputsStatesItsSequence`,
`TestARecorderRefusalAfterOperatorInputsStopsTheRun`,
`TestAResumedLogEndingInOperatorInputsAnswersTheNextInput`,
`TestAnInputSentAgainIsCheckedAgainstTheSequenceItWasSentWith`,
`TestAResumeWithAnApprovalStatesOneNextSequence`,
`TestTheOperatorInboxMustBeADirectoryThatExists`,
`TestTheOperatorInboxMustNotBeWritableByOthers`,
`TestTheOperatorInboxBelongsToAUserTheEngineDoesNotRunAs`,
`TestTheEngineWritesNothingIntoTheOperatorInbox`,
`TestTheEnginesNotesFolderIsItsOwn`, `TestAMarkerInTheInboxIsRefusedAtTheStart`,
`TestARecordAnEarlierLayoutDeliveredIsNotRecordedTwice`,
`TestARecordUnreadableAtRunTimeStopsTheDelivery`,
`TestAnUnlistableInboxAtRunTimeStopsTheDelivery`,
`TestTheProvisionerCreatesTheOperatorInbox`,
`TestNoNetworkFacingUnitCanWriteAnInstruction`,
`TestAnApprovalCannotUnderstateTheIncidentsSaleAttempt` (`cmd/engine`, how
the engine responds); `TestARefusalThatLeavesTheEngineNormalIsReplannedAtTheNextDecision`,
`TestTheOwnersClearanceEndsARebalanceInProgress`,
`TestAClearanceMustNameTheRebalanceInProgress`,
`TestBoostRefusesAClearanceOfAnOrderItNeverReleased`,
`TestAClearedNeverSentOrderIsNoLongerUndecided`,
`TestAClearanceOfNoUndecidedBoostOrderIsRefused`
(`internal/targetweight`); `TestReadEndStateFindsWhatAFreshRunMustBeToldOf`,
`TestAnApprovalNeverUnderstatesTheSaleAttempt`,
`TestProposeApprovalStatesTheEndStateOrClearsTheIncident`
(`internal/restart`); `TestADecodedRecordIsExactlyOneTheToolWrites`,
`TestARecordIsDeliveredAsAnOperatorInput` (`internal/operator`);
`TestTheOperatorReportListsEveryOperatorInput` (`internal/journalquery`);
`TestAnAcknowledgementTheOperatorToolRecordsStopsTheRepeats`
(`cmd/reporter`, the alert's key through the tool, the record decoded and
enveloped by the functions the engine delivers with, and no repeat after it
on either channel); `TestAnAlertAcknowledgementIsDeliveredAndJournalled`
(`cmd/engine`, the engine delivering and journalling it, with no refusal);
`TestARefusalRecordedAtAnotherSequenceStatesIt` (`transport`);
`TestRebalanceClearedValidate` (`internal/event`); for the retire command,
the owner's decision of 2026-10-22 (ADR 0026, point 2, "Boost", amended
2026-10-22) and `RetireTests` in `adapter/ibkr/tests/test_relay.py`
(`test_the_owners_retire_clears_the_stopped_order_and_the_relay_goes_on`,
`test_the_retire_command_refuses_an_order_that_is_not_stopped_as_unsendable`,
`test_the_retire_command_refuses_a_refusal_that_is_not_a_shape_ibkr_can_never_accept`,
`test_the_retire_command_refuses_anyone_but_the_owner`,
`test_the_retire_command_line`) and
`test_an_order_ibkr_can_never_accept_stops_until_the_owner_retires_it`
(`adapter/ibkr/tests/test_paper.py`);
`test_a_fresh_run_is_not_given_a_reading_that_misses_the_ended_runs_refused_sale`
and `test_a_fresh_run_is_not_given_a_reading_that_misses_a_sale_the_stated_book_holds`
(`adapter/ibkr/tests/test_post_close.py`, the first reading a fresh run's
engine is not given);
`deploy/rehearsal/test-operator-user.sh` (the provisioner gives an existing
`ti-operator` the group `ti-trader`, or stops naming the mismatch).

## Not built yet

- The settled-record check across a restart: today each run checks only the
  files it settled itself, from hashes in memory. Writing the hash into each
  `.delivered` and `.refused` note, and checking every settled file at each
  start, is not built yet ([When a settled record fails its
  check](#when-a-settled-record-fails-its-check)).
- The Roth IRA: it is on hold, its configuration is only a template with
  placeholders, and no engine or adapter runs for it. The
  Traditional IRA's engine has run in paper since 2026-11-30, fed by its
  own stream and adapter ([momentum](momentum.md), "Where this stands").
  A rebalance clearance acts on an IRA run today, including a rebalance a
  fresh run's approval carried in.
- Acknowledgements in `journal-query operator`: see [Acknowledging an alert](#acknowledging-an-alert).
- A day-trade counter is retired, for the joint account live and paper (owner
  decision 2026-12-16): none is built and none is kept by hand, because Boost
  decides once a day from the close, so its own rule makes no same-day round
  trips. Since 2026-12-10 the live joint account is also under the intraday
  margin standards, not the pattern-day-trader rule (the
  [margin-warning runbook](../runbooks/margin-warning.md), "An intraday
  margin call").
