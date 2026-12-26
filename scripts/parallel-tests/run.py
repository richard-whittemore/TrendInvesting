#!/usr/bin/env python3
"""Runs a unittest suite's modules in separate processes, several at once
(docs/development.md, "Parallel Python suites").

    run.py -s START [-t TOP] [-j WORKERS] [--split MODULE[.CLASS]]... [--alone MODULE]...

Start it in the folder `python3 -m unittest discover -s START -t TOP` would be
started in. Every START/test_*.py gets a process of its own; a --split module
gets one for each of its classes, and a --split class one for each of its tests
(its setUpClass then runs in each); an --alone module runs with no other beside
it. It exits 0 only when every process exited 0 with a report of its tests and
the tests run are exactly the ones one discovery of the whole suite finds, each
the same number of times. It signals only the processes it started and still
holds, and only when it is itself interrupted: its signal handler sends TERM to
each by its exact pid and arms a one-shot timer whose handler sends KILL, by
exact pid, to any still held GRACE seconds after the first signal, even while
the run is blocked writing; its ending sends TERM, then KILL at that same
deadline, through their Popen handles (docs/development.md, "Ending
processes").
"""
import argparse
from collections import Counter
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest

PATTERN = "test_*.py"
SIGNALS = (signal.SIGTERM, signal.SIGHUP, signal.SIGINT)
# The one name through which this script sends a signal by pid, called only from send() below.
kill = os.kill
# Seconds from the first interrupting signal to the KILL of any child still held; one deadline for all of them.
GRACE = 10.0
# The interval timer and the clock, module names so tests replace them (docs/development.md, "Ending processes").
arm = signal.setitimer
clock = time.monotonic


def flatten(suite):
    for item in suite:
        if isinstance(item, unittest.TestSuite):
            yield from flatten(item)
        else:
            yield item


def group(test_id):
    """A test's class, as its id names it: the id without the method."""
    return test_id.rpartition(".")[0]


class Recording(unittest.TextTestResult):
    """Keeps the id of each test that started, so a class skipped or failed in setUpClass is not counted as run."""

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.started = []

    def startTest(self, test):
        super().startTest(test)
        self.started.append(test.id())


def child(args):
    """In a child: discover args.pattern's tests (only args.only's, a class or one test, when set), then run them, or just list
    them under --list, and write their ids to args.report."""
    # As `python3 -m unittest` does, the starting folder is importable and this script's is not.
    here = os.path.dirname(os.path.realpath(__file__))
    sys.path[:] = [os.getcwd()] + [entry for entry in sys.path if os.path.realpath(entry) != here]
    tests = list(flatten(unittest.TestLoader().discover(args.start, args.pattern, args.top)))
    if args.only:
        tests = [test for test in tests if args.only in (test.id(), group(test.id()))]
    if args.list:
        ids, skipped, passed = [test.id() for test in tests], 0, True
    else:
        runner = unittest.TextTestRunner(resultclass=Recording, warnings=None if sys.warnoptions else "default")
        result = runner.run(unittest.TestSuite(tests))
        ids, skipped, passed = result.started, len(result.skipped), result.wasSuccessful()
    Path(args.report).write_text(json.dumps([ids, skipped]))
    return 0 if passed else 1


class Unit:
    """One child process: a module's tests, one class's, or one test."""

    def __init__(self, name, pattern, only=None, listing=False):
        self.name, self.pattern, self.only, self.listing = name, pattern, only, listing
        self.ids, self.skipped, self.problem, self.seconds, self.output = [], 0, None, 0.0, ""
        self.tmp = self.process = None
        # True from just before any Popen call that can reap the child (poll, wait, terminate, kill) until a poll
        # returns None; once a call has read a status, or the ending has begun, it stays True. The handler never
        # signals a unit with it set, since the child's pid may then be free for another process.
        self.reaped = False

    def start(self, args, work):
        self.folder = Path(tempfile.mkdtemp(dir=work))
        # Short, because a test's Unix socket path is bounded (104 bytes on macOS).
        self.tmp = tempfile.mkdtemp(prefix="p")
        command = [sys.executable, os.path.abspath(__file__), "-s", args.start, "--pattern", self.pattern,
                   "--report", str(self.folder / "report")]
        if args.top:
            command += ["-t", args.top]
        if self.only:
            command += ["--only", self.only]
        if self.listing:
            command += ["--list"]
        self.began = time.monotonic()
        with open(self.folder / "output", "wb") as output:
            # A signal recorded since the start loop's check (during the start line, the folders or this file)
            # launches no child; the unit is already in the running list, so its temporary folder is still removed.
            check_interrupted()
            self.process = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=output,
                                            stderr=subprocess.STDOUT, env=dict(os.environ, TMPDIR=self.tmp))

    def finish(self):
        """Read the ended child's result: a problem unless it exited 0 and reported at least one test."""
        self.seconds = time.monotonic() - self.began
        self.output = (self.folder / "output").read_text(errors="replace")
        status = self.process.returncode
        try:
            self.ids, self.skipped = json.loads((self.folder / "report").read_text())
        except (OSError, ValueError):
            self.problem = "no report of its tests (exit status {})".format(status)
        else:
            if status != 0:
                self.problem = "exit status {}".format(status)
            elif not self.ids:
                self.problem = "no tests"
        self.remove_tmp()

    def ended(self):
        """Whether the child has ended, by a poll made with the reaped flag set (and cleared only if it runs on)."""
        self.reaped = True
        if self.process.poll() is None:
            self.reaped = False
            return False
        return True

    def terminate(self):
        """Ask the child, if it is still running, to end. From here on the unit is never the handler's."""
        if self.process is not None:
            self.reaped = True
            if self.process.poll() is None:
                self.process.terminate()

    def stop(self, until):
        """Wait, until the clock reads until, for a child told to terminate, kill it if it does not end, and remove
        its temporary folder. A deadline already past still polls once."""
        if self.process is not None:
            self.reaped = True
            try:
                self.process.wait(max(0, until - clock()))
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        self.remove_tmp()

    def show(self):
        """Print what an ended child had printed."""
        if self.process is not None:
            try:
                print("parallel-tests: interrupted: ending {}".format(self.name), flush=True)
                print((self.folder / "output").read_text(errors="replace"), flush=True)
            except OSError:
                pass  # its output cannot be read or shown; the other children's must still be tried

    def remove_tmp(self):
        if self.tmp is not None:
            shutil.rmtree(self.tmp, ignore_errors=True)


def run_units(units, workers, args, work):
    """Run the units, at most workers at once, printing each one's name as it starts and its result as it ends."""
    global RUNNING
    waiting, running = list(units), []
    # The handler's view of the running units: this same list, bound before any unit joins it.
    RUNNING = running
    try:
        while waiting or running:
            check_interrupted()
            while waiting and len(running) < workers:
                check_interrupted()  # between one start and the next: a signal recorded before this check starts no further child
                unit = waiting.pop(0)
                running.append(unit)  # before it starts, so an interruption in between still ends it
                print("start {:21}{}".format("", unit.name), flush=True)
                unit.start(args, work)
            ended = [unit for unit in running if unit.ended()]
            # The handler skips a unit being polled; this check stops the run before any write after such a skip.
            check_interrupted()
            for unit in ended:
                unit.finish()
                check_interrupted()  # after the read, before any print: a signal recorded meanwhile prints no result
                running.remove(unit)
                if unit.listing and not unit.problem:
                    continue
                skipped = " ({} skipped)".format(unit.skipped) if unit.skipped else ""
                print("{:<4} {:7.1f}s {:5d} tests  {}{}".format("FAIL" if unit.problem else "ok", unit.seconds,
                                                               len(unit.ids), unit.name, skipped), flush=True)
                if unit.problem:
                    print("{}: {}\n{}\n--- end of {}".format(unit.name, unit.problem, unit.output, unit.name),
                          flush=True)
            if not ended:
                time.sleep(.02)
    finally:
        if running:  # interrupted: end every child, whatever else arrives meanwhile
            # Ignored before the first terminate, and never handled again in this run.
            for number in SIGNALS:
                signal.signal(number, signal.SIG_IGN)
            # One deadline for every child, fixed before the first terminate, so k children ignoring TERM wait
            # one grace in all, not k.
            until = deadline()
            for unit in running:
                unit.terminate()
            # Every child is ended before any output is printed, so no KILL waits behind a write that blocks.
            for unit in running:
                unit.stop(until)
            for unit in running:
                unit.show()
        cancel()  # whether or not anything ran, no timer outlives the run's ending
        # Not reached if stop() raised; the reference then keeps its units, which is safe because terminate()
        # already set reaped on every such unit, so send() skips them.
        RUNNING = []


def split(module, ids, split_classes):
    """The units of a split module: one for each class, or for each test of a class in split_classes, which loses
    the classes found."""
    units = []
    # An id is the module's dotted name under the top folder, then the class and the method.
    classes = dict.fromkeys(group(i) for i in ids if module in group(i).split(".")[:-1])
    for only in classes:
        name = "{}.{}".format(module, only.rpartition(".")[2])
        if name in split_classes:
            split_classes.discard(name)
            tests = dict.fromkeys(i for i in ids if group(i) == only)
            units += [Unit("{}.{}".format(name, i.rpartition(".")[2]), module + ".py", i) for i in tests]
        else:
            units.append(Unit(name, module + ".py", only))
    # The classes whose tests are split first: they are named for being the longest.
    return sorted(units, key=lambda unit: unit.only in classes)


def parent(args, work):
    files = sorted(Path(args.start).glob(PATTERN), key=lambda f: (-f.stat().st_size, f.name))
    modules = [f.stem for f in files]
    unknown = sorted({name.partition(".")[0] for name in args.split + args.alone} - set(modules))
    if unknown:
        print("parallel-tests: FAILED: no module {} in {}".format(", ".join(unknown), args.start))
        return 1
    listing = Unit("discovery", PATTERN, listing=True)
    run_units([listing], 1, args, work)
    if listing.problem:
        print("parallel-tests: FAILED: discovery found no test to run in {}".format(args.start))
        return 1

    # Split modules first, then the largest files: a rough longest-first order, so no long one starts last.
    together, alone = [], []
    split_modules = {name.partition(".")[0] for name in args.split}
    split_classes = {name for name in args.split if "." in name}
    for module in sorted(modules, key=lambda m: m not in split_modules):
        units = [Unit(module, module + ".py")]
        if module in split_modules:
            units = split(module, listing.ids, split_classes) or units
        (alone if module in args.alone else together).extend(units)
    if split_classes:
        print("parallel-tests: FAILED: no class {} in {}".format(", ".join(sorted(split_classes)), args.start))
        return 1
    run_units(together, args.jobs, args, work)
    run_units(alone, 1, args, work)

    found = Counter(listing.ids)
    ran = Counter(i for unit in together + alone for i in unit.ids)
    failed = [unit.name for unit in together + alone if unit.problem]
    for title, ids in (("discovered but not run", found - ran), ("run but not discovered", ran - found)):
        for test_id in sorted(ids.elements()):
            print("{}: {}".format(title, test_id))
    if failed:
        print("failed: " + ", ".join(failed))
    ok = not failed and ran == found
    skipped = sum(unit.skipped for unit in together + alone)
    check_interrupted()  # a signal recorded as the last child was read prints no success summary
    print("parallel-tests: {}: {} tests run, {} discovered{}".format(
        "ok" if ok else "FAILED", sum(ran.values()), sum(found.values()),
        ", {} skipped".format(skipped) if skipped else ""))
    return 0 if ok else 1


# The first signal that asked this run to end: a list, empty until one arrives. The handler raises nothing: an
# exception raised from inside the handler could surface in the middle of a Popen call (just after poll took the
# handle's waitpid lock, say), leaving the handle unusable and the later wait on that child unable to return.
# The run ends at its own check instead, between one Popen call and the next (docs/development.md, "Ending
# processes").
INTERRUPTED = []
# The clock's reading when that first signal arrived, or None: the anchor of the one shared deadline.
FIRST_AT = None
# The running units, the same list object run_units appends to and removes from. Handlers run between bytecodes
# or inside C calls that check for signals; list append, remove and copy do not, so the handler's copy is whole.
# Unit must not define __eq__, so remove compares by identity.
RUNNING = []


def send(signum):
    """Send TERM or KILL, by its exact pid, to each running child that cannot have been reaped: the one place this
    script calls kill. It never calls into Popen (its poll can reap a pid before setting returncode), never waits,
    prints or takes a lock, and lets no exception out."""
    if signum not in (signal.SIGTERM, signal.SIGKILL):
        return
    for unit in list(RUNNING):
        process = unit.process
        if process is None or unit.reaped:
            continue
        pid = process.pid
        if type(pid) is not int or not 1 < pid <= 2 ** 31 - 1:
            continue  # never -1 (every process), 0 (this group), 1, or a pid kill(2) would narrow to one
        try:
            kill(pid, signum)
        except Exception:
            pass  # gone already, or refused: the run's own ending still waits for it


def interrupted(signum, frame):
    """Record the first signal and when it came, send TERM to each running child, then, on the first signal only,
    arm the one-shot timer whose handler, on_alarm, sends KILL GRACE seconds later. The handler also runs inside a
    write blocked on a full pipe, where the run's checks do not, so the children must end from here. Later
    signals send TERM again but neither re-arm the timer nor move the deadline. A clock or timer failure stops no
    TERM, and no exception gets out."""
    global FIRST_AT
    first = not INTERRUPTED
    if first:
        INTERRUPTED.append(signum)
        try:
            FIRST_AT = clock()
        except Exception:
            pass  # left None: the ending's deadline then counts from its own start
    send(signal.SIGTERM)
    if first:
        try:
            arm(signal.ITIMER_REAL, GRACE)
        except Exception:
            pass  # no timer: the ending's own deadline still bounds a run whose output drains


def on_alarm(signum, frame):
    """SIGALRM: KILL each child still held once the grace has run out, but only if the run was interrupted, so a
    stray SIGALRM ends nothing. It leaves the run's recorded signal, and so its exit status, unchanged."""
    if INTERRUPTED:
        send(signal.SIGKILL)


def deadline():
    """When the ending sends KILL: GRACE after the first signal, or after now if no signal was recorded (a closed
    reader) or its time could not be read."""
    if INTERRUPTED and FIRST_AT is not None:
        return FIRST_AT + GRACE
    return clock() + GRACE


def cancel():
    """Clear the timer, if one is pending; a failure is swallowed, since on_alarm sends nothing to a reaped unit."""
    try:
        arm(signal.ITIMER_REAL, 0)
    except Exception:
        pass


def check_interrupted():
    """End the run, as a signal would, once one has asked it to."""
    if INTERRUPTED:
        raise SystemExit(128 + INTERRUPTED[0])


def main():
    parser = argparse.ArgumentParser(description="Run a unittest suite's modules in parallel processes.")
    parser.add_argument("-s", dest="start", required=True, help="the folder of test modules")
    parser.add_argument("-t", dest="top", help="the suite's top-level folder")
    parser.add_argument("-j", dest="jobs", type=int, default=min(4, os.cpu_count() or 1), help="processes at once")
    parser.add_argument("--split", action="append", default=[], help="a module run one class to a process, or MODULE.CLASS one test to a process")
    parser.add_argument("--alone", action="append", default=[], help="a module run beside no other")
    for internal in ("--pattern", "--only", "--report"):
        parser.add_argument(internal, help=argparse.SUPPRESS)
    parser.add_argument("--list", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.report:
        return child(args)
    if args.jobs < 1:
        parser.error("-j must be at least 1")
    # A child stays a zombie, its pid not reusable, until its poll reaps it, only while SIGCHLD has its default
    # action: an ignored one (inherited across exec on Linux) would free its pid and lose its status.
    signal.signal(signal.SIGCHLD, signal.SIG_DFL)
    # Installed before the handler that arms the timer, so no timer can fire while SIGALRM has its default action
    # (which would end the run as SIGALRM). It is never ignored, which later children would inherit across exec.
    signal.signal(signal.SIGALRM, on_alarm)
    for number in SIGNALS:
        signal.signal(number, interrupted)
    try:
        with tempfile.TemporaryDirectory(prefix="p") as work:
            status = parent(args, work)
    finally:
        # A first signal outside a run of children (in parent's own prints) arms a timer with nothing to kill;
        # cleared before anything else, however parent ended.
        cancel()
    # Nothing reads a record after the check below, so each signal's default action comes back first: a signal
    # from here on ends the run as that signal, and one recorded before is failed by the check. Output is
    # flushed first, because a default-action ending discards buffered output and its summary.
    sys.stdout.flush()
    for number in SIGNALS:
        signal.signal(number, signal.SIG_DFL)
    # A first signal during the flush or that loop still armed a timer; after the loop none can.
    cancel()
    check_interrupted()  # a signal after the last child ended still fails the run
    return status


if __name__ == "__main__":
    sys.exit(main())
