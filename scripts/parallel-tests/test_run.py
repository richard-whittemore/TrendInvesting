"""Tests of run.py: a unittest suite run one module (or class) to a process passes only when every discovered
test ran once and passed (docs/development.md, "Parallel Python suites"). Each test runs run.py on a small suite
it writes itself."""
import ast
import fcntl
import importlib.util
import json
import os
import re
import signal
import struct
from pathlib import Path
import subprocess
import sys
import tempfile
import termios
import textwrap
import time
import types
import unittest
from unittest import mock

RUN = Path(__file__).resolve().parent / "run.py"

PASSING = """
    import unittest
    class A(unittest.TestCase):
        def test_one(self): pass
        def test_two(self): pass
    class B(unittest.TestCase):
        def test_three(self): pass
"""


# The only calls of send run.py may make: TERM from the interrupt handler, KILL from the SIGALRM handler.
ALLOWED_SENDS = {("interrupted", "signal.SIGTERM"), ("on_alarm", "signal.SIGKILL")}


def unexpected(calls):
    """Whether a sample signals anywhere run.py's single send site, called only as ALLOWED_SENDS, does not."""
    return (set(calls.kills) - {"send"} or calls.values or calls.os_kill > 1 or calls.forbidden or calls.ends
            or calls.rebound or set(calls.sends) - ALLOWED_SENDS)


def signal_sites(source):
    """Where source can signal a process: calls of the module-level kill name (kills), calls of the module-level
    send function, with their one argument (sends), either name used any other way or as a string (values), os.kill
    mentions (os_kill), any other signalling or reaping API (forbidden), and terminate or kill on any object but the
    two Popen sites run.py's ending owns (ends)."""
    allowed_ends = {("run_units", "terminate", "unit"), ("Unit.terminate", "terminate", "self.process"),
                    ("Unit.stop", "kill", "self.process")}
    guarded = ("kill", "send")
    names = ("kill", "send", "terminate", "killpg", "pthread_kill", "send_signal", "pidfd_send_signal", "pidfd_open")

    class Calls(ast.NodeVisitor):
        def __init__(self):
            self.where, self.kills, self.sends, self.values = [], [], [], []
            self.os_kill, self.forbidden, self.ends, self.bound, self.rebound, self.send_defs = 0, [], [], 0, [], 0

        def visit_FunctionDef(self, node):
            if node.name == "kill" or (node.name == "send" and self.where):
                self.rebound.append("def " + node.name)
            elif node.name == "send":
                self.send_defs += 1
            self.where.append(node.name)
            self.generic_visit(node)
            self.where.pop()

        visit_ClassDef = visit_AsyncFunctionDef = visit_FunctionDef

        def visit_Assign(self, node):
            value = node.value
            if (not self.where and len(node.targets) == 1 and isinstance(node.targets[0], ast.Name)
                    and node.targets[0].id == "kill" and isinstance(value, ast.Attribute) and value.attr == "kill"
                    and isinstance(value.value, ast.Name) and value.value.id == "os"):
                self.bound += 1
                self.os_kill += 1
            else:
                self.generic_visit(node)

        def visit_arg(self, node):
            if node.arg in guarded:
                self.rebound.append("argument " + node.arg)

        def visit_alias(self, node):
            if (node.asname or node.name) in guarded:
                self.rebound.append("import as " + (node.asname or node.name))

        def visit_ExceptHandler(self, node):
            if node.name in guarded:
                self.rebound.append("except as " + node.name)
            self.generic_visit(node)

        def visit_MatchAs(self, node):
            if node.name in guarded:
                self.rebound.append("match capture " + node.name)
            self.generic_visit(node)

        visit_MatchStar = visit_MatchAs

        def visit_MatchMapping(self, node):
            if node.rest in guarded:
                self.rebound.append("match capture " + node.rest)
            self.generic_visit(node)

        def visit_Global(self, node):
            for name in set(node.names) & set(guarded):
                self.rebound.append("global " + name)

        visit_Nonlocal = visit_Global

        def visit_Call(self, node):
            if isinstance(node.func, ast.Name) and node.func.id == "kill":
                self.kills.append(".".join(self.where))
                for child in node.args + node.keywords:
                    self.visit(child)
            elif isinstance(node.func, ast.Name) and node.func.id == "send":
                shape = ast.unparse(node.args[0]) if len(node.args) == 1 and not node.keywords else ast.unparse(node)
                self.sends.append((".".join(self.where), shape))
                for child in node.args + node.keywords:
                    self.visit(child)
            else:
                self.generic_visit(node)

        def visit_Name(self, node):
            if node.id in guarded and isinstance(node.ctx, ast.Load):
                self.values.append(".".join(self.where))
            elif node.id in guarded:
                self.rebound.append("bound " + node.id)

        def visit_Expr(self, node):
            if not (isinstance(node.value, ast.Constant) and isinstance(node.value.value, str)):
                self.generic_visit(node)  # a bare string statement (a docstring) runs nothing

        def visit_Constant(self, node):
            if isinstance(node.value, str) and (node.value in names + ("wait", "waitpid") or any(
                    word in node.value for word in ("pkill", "killall")) or re.search(
                        r"(^|[\s/;&|(`'\"])kill(\s|$)", node.value)):
                self.forbidden.append(repr(node.value))

        def visit_Attribute(self, node):
            on_os = isinstance(node.value, ast.Name) and node.value.id == "os"
            if on_os and node.attr == "kill":
                self.os_kill += 1
            elif node.attr in ("terminate", "kill") and (".".join(self.where), node.attr,
                                                         ast.unparse(node.value)) not in allowed_ends:
                self.ends.append(".".join(self.where + [node.attr]))
            if node.attr in ("killpg", "pthread_kill", "send_signal", "wait3", "wait4", "waitid",
                             "pidfd_send_signal", "pidfd_open") or (
                    on_os and node.attr in ("wait", "waitpid")):
                self.forbidden.append(node.attr)
            self.generic_visit(node)

        def visit_ImportFrom(self, node):
            if node.module in ("os", "signal", "posix"):
                self.forbidden.append("from {} import".format(node.module))
            self.generic_visit(node)

    calls = Calls()
    calls.visit(ast.parse(source))
    # The one os.kill mention must be the module-level assignment of the name kill; any other mention is an alias.
    if calls.os_kill != calls.bound:
        calls.rebound.append("os.kill used other than as `kill = os.kill`")
    if calls.send_defs > 1:
        calls.rebound.append("send defined more than once")
    return calls


class RunTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.suite = self.root / "suite"
        self.suite.mkdir()
        self.tmp = self.root / "tmp"
        self.tmp.mkdir()

    def write(self, name, source):
        (self.suite / name).write_text(textwrap.dedent(source))

    def run_suite(self, *extra, start="suite"):
        done = subprocess.run([sys.executable, str(RUN), "-s", start, "-j", "2", *extra], cwd=self.root,
                              env=dict(os.environ, TMPDIR=str(self.tmp)), stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True, timeout=60)
        return done.returncode, done.stdout

    def assertFails(self, *wanted, extra=()):
        status, out = self.run_suite(*extra)
        self.assertEqual(status, 1, out)
        for text in wanted:
            self.assertIn(text, out)
        self.assertNotIn("parallel-tests: ok", out)

    def test_an_all_pass_run_reports_each_module_and_the_discovered_total(self):
        self.write("test_a.py", PASSING)
        self.write("test_b.py", PASSING)
        status, out = self.run_suite()
        self.assertEqual(status, 0, out)
        self.assertRegex(out, r"(?m)^ok +[0-9.]+s +3 tests +test_a$")
        self.assertRegex(out, r"(?m)^ok +[0-9.]+s +3 tests +test_b$")
        self.assertIn("parallel-tests: ok: 6 tests run, 6 discovered", out)

    def test_a_failing_module_fails_the_run_with_its_whole_output(self):
        self.write("test_a.py", PASSING)
        self.write("test_bad.py", """
            import unittest
            class Bad(unittest.TestCase):
                def test_bad(self):
                    print("the module's own output")
                    self.assertEqual(1, 2)
        """)
        self.assertFails("test_bad", "the module's own output", "AssertionError: 1 != 2")

    def test_skipped_tests_are_counted_in_the_output(self):
        self.write("test_a.py", """
            import unittest
            class A(unittest.TestCase):
                @unittest.skip("not here")
                def test_one(self): pass
                def test_two(self): pass
        """)
        status, out = self.run_suite()
        self.assertEqual(status, 0, out)
        self.assertRegex(out, r"(?m)^ok +[0-9.]+s +2 tests +test_a \(1 skipped\)$")
        self.assertIn("parallel-tests: ok: 2 tests run, 2 discovered, 1 skipped", out)

    def test_an_unexpected_success_fails_the_run(self):
        self.write("test_a.py", """
            import unittest
            class A(unittest.TestCase):
                @unittest.expectedFailure
                def test_one(self): pass
        """)
        self.assertFails("test_a")

    def test_a_child_that_exits_zero_midway_fails_the_run(self):
        self.write("test_a.py", """
            import os, unittest
            class A(unittest.TestCase):
                def test_one(self): os._exit(0)
        """)
        self.assertFails("test_a", "no report")

    def test_a_child_killed_by_a_signal_fails_the_run(self):
        self.write("test_a.py", """
            import signal, unittest
            class A(unittest.TestCase):
                def test_one(self): signal.raise_signal(signal.SIGKILL)
        """)
        self.assertFails("test_a", "exit status -9")

    def test_a_child_that_fails_after_its_tests_passed_fails_the_run(self):
        self.write("test_a.py", """
            import atexit, os, unittest
            class A(unittest.TestCase):
                def test_one(self): atexit.register(os._exit, 3)
        """)
        self.assertFails("test_a", "exit status 3")

    def test_a_module_that_cannot_be_imported_fails_the_run(self):
        self.write("test_a.py", PASSING)
        self.write("test_broken.py", "import no_such_module_anywhere\n")
        self.assertFails("test_broken", "no_such_module_anywhere")

    def test_a_module_with_no_tests_fails_the_run(self):
        self.write("test_a.py", PASSING)
        self.write("test_empty.py", "import unittest\n")
        self.assertFails("test_empty", "no tests")

    def test_a_suite_with_no_modules_fails_the_run(self):
        self.assertFails("no test")

    def test_a_discovered_test_no_child_ran_fails_the_run(self):
        # Discovery descends into a package; the runner starts only the start folder's own modules.
        self.write("test_a.py", PASSING)
        (self.suite / "sub").mkdir()
        self.write("sub/__init__.py", "")
        self.write("sub/test_c.py", PASSING)
        self.assertFails("3 tests run, 6 discovered", "test_c.A.test_one")

    def test_a_module_whose_tests_differ_in_its_child_fails_the_run(self):
        self.write("test_a.py", """
            import os, unittest
            from pathlib import Path
            seen = Path(__file__).with_name("seen")
            class A(unittest.TestCase):
                def test_one(self): pass
                if not seen.exists():
                    def test_two(self): pass
            seen.touch()
        """)
        self.assertFails("1 tests run, 2 discovered", "test_a.A.test_two")

    def test_a_class_skipped_before_its_tests_start_is_not_counted_as_run(self):
        self.write("test_a.py", """
            import unittest
            class A(unittest.TestCase):
                @classmethod
                def setUpClass(cls): raise unittest.SkipTest("not here")
                def test_one(self): pass
        """)
        self.assertFails("0 tests run, 1 discovered", "test_a.A.test_one")

    def test_a_split_module_runs_each_class_in_its_own_process(self):
        self.write("test_a.py", PASSING)
        status, out = self.run_suite("--split", "test_a")
        self.assertEqual(status, 0, out)
        self.assertRegex(out, r"(?m)^ok +[0-9.]+s +2 tests +test_a\.A$")
        self.assertRegex(out, r"(?m)^ok +[0-9.]+s +1 tests +test_a\.B$")
        self.assertIn("3 tests run, 3 discovered", out)

    def test_a_split_class_runs_each_test_in_its_own_process(self):
        self.write("test_a.py", PASSING)
        status, out = self.run_suite("--split", "test_a.A")
        self.assertEqual(status, 0, out)
        for count, name in ((1, r"test_a\.A\.test_one"), (1, r"test_a\.A\.test_two"), (1, r"test_a\.B")):
            self.assertRegex(out, r"(?m)^ok +[0-9.]+s +{} tests +{}$".format(count, name))
        self.assertIn("3 tests run, 3 discovered", out)

    def test_a_split_class_that_does_not_exist_is_refused(self):
        self.write("test_a.py", PASSING)
        self.assertFails("test_a.Gone", extra=("--split", "test_a.Gone"))

    def test_a_split_module_that_cannot_be_imported_shows_its_error(self):
        self.write("test_a.py", "import no_such_module_anywhere\n")
        self.assertFails("test_a", "no_such_module_anywhere", extra=("--split", "test_a"))

    def write_hanging(self, *modules, on_term="", sleep=30):
        """Write modules whose one test hangs for sleep seconds (first doing on_term), marking it with a .hung file
        and holding a .lock file's lock until its process ends."""
        for name in modules:
            self.write(name + ".py", """
                import fcntl, os, signal, time, unittest
                from pathlib import Path
                here = Path(__file__)
                class A(unittest.TestCase):
                    def test_one(self):
                        lock = open(here.with_suffix(".lock"), "w")  # held until this process ends
                        fcntl.flock(lock, fcntl.LOCK_EX)
                        {}
                        print("printed before it hung", flush=True)
                        here.with_suffix(".hung").touch()
                        time.sleep({})
            """.format(on_term, sleep))

    def assertEnded(self, *modules):
        """Fails unless every module's process has ended and no temporary folder is left."""
        for name in modules:
            with open(self.suite / (name + ".lock")) as lock:
                try:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    self.fail("{}'s process is still running".format(name))
        self.assertEqual(os.listdir(self.tmp), [])

    def interrupt(self, *modules, on_term="", before=lambda run: None):
        """Run modules whose one test hangs (first doing on_term), interrupt the run once each is hanging, and
        return its output; before(run) is called just before. Fails unless the run failed, every child ended and
        no temporary folder is left."""
        self.write_hanging(*modules, on_term=on_term)
        run = subprocess.Popen([sys.executable, str(RUN), "-s", "suite", "-j", "2"], cwd=self.root,
                               stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
                               env=dict(os.environ, TMPDIR=str(self.tmp)))
        self.addCleanup(run.stdout.close)
        for name in modules:
            self.wait_for(name + ".hung")
        before(run)
        run.terminate()  # the run this test started, and nothing else
        out = "" if run.stdout.closed else run.stdout.read()
        self.assertNotEqual(run.wait(20), 0, out)
        self.assertEnded(*modules)
        return out

    def wait_for(self, name):
        deadline = time.monotonic() + 20
        while not (self.suite / name).exists():
            self.assertLess(time.monotonic(), deadline, name)
            time.sleep(.02)

    def test_an_interrupted_run_fails_and_ends_the_child_it_started(self):
        out = self.interrupt("test_a")
        self.assertIn("ending test_a", out)
        self.assertIn("printed before it hung", out)
        # The start line alone names a hung test when the run is killed outright.
        self.assertRegex(out, r"(?m)^start +test_a$")

    def test_an_interrupted_run_whose_output_is_closed_ends_every_child(self):
        self.interrupt("test_a", "test_b", before=lambda run: run.stdout.close())

    def test_an_interrupt_that_arrives_inside_a_child_poll_still_ends_every_child(self):
        # A signal is handled between any two bytecodes, so it can arrive just after Popen.poll took the handle's
        # waitpid lock and before the poll's try releases it. The driver delivers it at exactly that point, once
        # both children hang: a run that ends from inside its handler leaves the lock held, and its later wait
        # on that child can never return.
        self.write_hanging("test_a", "test_b")
        (self.root / "driver.py").write_text(textwrap.dedent("""
            import importlib.util, signal, subprocess, sys
            from pathlib import Path
            suite = Path("suite")
            spec = importlib.util.spec_from_file_location("run", sys.argv[1])
            run = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(run)
            fired = []
            class Tripping:
                def __init__(self, lock): self.lock = lock
                def acquire(self, *args):
                    got = self.lock.acquire(*args)
                    if got and not fired and all((suite / n).exists() for n in ("test_a.hung", "test_b.hung")):
                        fired.append(True)
                        signal.raise_signal(signal.SIGTERM)
                    return got
                def release(self): self.lock.release()
                def __enter__(self): self.acquire(); return self
                def __exit__(self, *exc): self.release()
            init = subprocess.Popen.__init__
            def tripping_init(self, *args, **kwargs):
                init(self, *args, **kwargs)
                self._waitpid_lock = Tripping(self._waitpid_lock)
            subprocess.Popen.__init__ = tripping_init
            sys.argv = [sys.argv[1], "-s", "suite", "-j", "2"]
            sys.exit(run.main())
        """))
        try:
            done = subprocess.run([sys.executable, "driver.py", str(RUN)], cwd=self.root, stdout=subprocess.PIPE,
                                  stderr=subprocess.STDOUT, text=True, env=dict(os.environ, TMPDIR=str(self.tmp)),
                                  timeout=30)
        except subprocess.TimeoutExpired as hung:
            self.fail("the run did not end after its interrupt: {}".format(hung.output))
        self.assertNotEqual(done.returncode, 0, done.stdout)
        self.assertIn("ending test_a", done.stdout)
        self.assertIn("ending test_b", done.stdout)
        self.assertEnded("test_a", "test_b")

    def test_an_interrupt_while_children_start_starts_no_more(self):
        # The run ends at its own check between one Popen call and the next (docs/development.md, "Ending
        # processes"): a signal recorded as the first test child starts must stop the start loop before the
        # second, and still end the one it started. The driver waits for that child to hang, holding its lock,
        # so its end is seen.
        self.write_hanging("test_a", "test_b")
        (self.root / "driver.py").write_text(textwrap.dedent("""
            import importlib.util, signal, sys, time
            from pathlib import Path
            spec = importlib.util.spec_from_file_location("run", sys.argv[1])
            run = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(run)
            start = run.Unit.start
            def signalled_start(self, *args):
                start(self, *args)
                if not self.listing:
                    deadline = time.monotonic() + 20
                    while not (Path("suite") / (self.name + ".hung")).exists() and time.monotonic() < deadline:
                        time.sleep(.02)
                    if not (Path("suite") / (self.name + ".hung")).exists():
                        print("driver: " + self.name + " never hung", flush=True)
                    signal.raise_signal(signal.SIGTERM)
            run.Unit.start = signalled_start
            sys.argv = [sys.argv[1], "-s", "suite", "-j", "2"]
            sys.exit(run.main())
        """))
        done = subprocess.run([sys.executable, "driver.py", str(RUN)], cwd=self.root, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True, env=dict(os.environ, TMPDIR=str(self.tmp)),
                              timeout=60)
        self.assertEqual(done.returncode, 128 + signal.SIGTERM, done.stdout)
        self.assertNotIn("never hung", done.stdout)  # the end below is checked only on a child that hung
        self.assertEqual(re.findall(r"(?m)^start +(test_[ab])$", done.stdout), ["test_a"], done.stdout)
        self.assertEnded("test_a")

    def test_a_signal_after_the_last_child_ended_still_fails_the_run(self):
        # The handler only records a signal, so one that arrives after every child has ended must still fail
        # the run at main's own check. The driver delivers it just after the passing suite's run returns.
        self.write("test_a.py", PASSING)
        (self.root / "driver.py").write_text(textwrap.dedent("""
            import importlib.util, signal, sys
            spec = importlib.util.spec_from_file_location("run", sys.argv[1])
            run = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(run)
            parent = run.parent
            def signalled_after(*args):
                status = parent(*args)
                signal.raise_signal(signal.SIGTERM)
                return status
            run.parent = signalled_after
            sys.argv = [sys.argv[1], "-s", "suite", "-j", "2"]
            sys.exit(run.main())
        """))
        done = subprocess.run([sys.executable, "driver.py", str(RUN)], cwd=self.root, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True, env=dict(os.environ, TMPDIR=str(self.tmp)),
                              timeout=60)
        self.assertIn("parallel-tests: ok", done.stdout)  # the suite itself passed
        self.assertEqual(done.returncode, 128 + signal.SIGTERM, done.stdout)

    def drive(self, patch):
        """Run run.py's main in a driver process and return the driver's exit status and output. Before main
        runs, patch (Python source that sees the loaded run.py module as run) changes it."""
        (self.root / "driver.py").write_text(textwrap.dedent("""
            import importlib.util, signal, sys
            from pathlib import Path
            spec = importlib.util.spec_from_file_location("run", sys.argv[1])
            run = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(run)
        """) + textwrap.dedent(patch) + textwrap.dedent("""
            sys.argv = [sys.argv[1], "-s", "suite", "-j", "2"]
            sys.exit(run.main())
        """))
        done = subprocess.run([sys.executable, "driver.py", str(RUN)], cwd=self.root, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True, env=dict(os.environ, TMPDIR=str(self.tmp)),
                              timeout=60)
        return done.returncode, done.stdout

    def test_a_signal_just_after_the_final_check_still_fails_the_run(self):
        # Once the last check has passed, nothing reads a recorded signal, so main puts back each signal's default
        # action first: a TERM after that check ends the run as TERM, never with the suite's own status 0.
        self.write("test_a.py", PASSING)
        status, out = self.drive("""
            parent, check, done = run.parent, run.check_interrupted, []
            def parent_then_done(*args):
                status = parent(*args)
                done.append(True)
                return status
            def signalled_after_the_final_check():
                check()
                if done:
                    signal.raise_signal(signal.SIGTERM)
            run.parent, run.check_interrupted = parent_then_done, signalled_after_the_final_check
        """)
        self.assertEqual(status, -signal.SIGTERM, out)
        self.assertIn("parallel-tests: ok", out)  # output is flushed before a default-action ending can drop it

    def test_an_interrupt_during_the_last_poll_prints_no_success_summary(self):
        # A signal recorded as the last child is read, after the start loop's last check, must fail the run before
        # its summary, so no "ok" summary is printed for a run that exits as interrupted.
        self.write("test_a.py", PASSING)
        status, out = self.drive("""
            finish = run.Unit.finish
            def signalled_finish(self):
                finish(self)
                if not self.listing:
                    signal.raise_signal(signal.SIGTERM)
            run.Unit.finish = signalled_finish
        """)
        self.assertEqual(status, 128 + signal.SIGTERM, out)
        self.assertNotIn("parallel-tests: ok", out)

    def test_an_interrupt_prints_no_result_for_a_child_that_ended_in_the_same_sweep(self):
        # Two children are found ended in one sweep and the interrupt is recorded while the first one's result is
        # read: the run checks after that read and before any print, so no "ok" line is printed, and both
        # children are still ended and shown.
        self.write("test_a.py", PASSING)
        self.write("test_b.py", PASSING)
        status, out = self.drive("""
            ended = run.Unit.ended
            def both_ended(self):
                if not self.listing:
                    for unit in run.RUNNING:
                        unit.process.wait()
                return ended(self)
            run.Unit.ended = both_ended
            finish = run.Unit.finish
            def signalled_finish(self):
                finish(self)
                if not self.listing:
                    signal.raise_signal(signal.SIGTERM)
            run.Unit.finish = signalled_finish
        """)
        self.assertEqual(status, 128 + signal.SIGTERM, out)
        self.assertEqual(len(re.findall(r"(?m)^ok ", out)), 0, out)
        for name in ("test_a", "test_b"):
            self.assertIn("parallel-tests: interrupted: ending {}".format(name), out)
        self.assertEqual(os.listdir(self.tmp), [])

    def test_an_interrupt_before_a_child_is_launched_launches_none(self):
        # A signal recorded after the start loop's check, here as the start line is printed, must stop the run
        # before that child's Popen, and the unit's half-made temporary folder must still be removed.
        self.write("test_a.py", PASSING)
        status, out = self.drive("""
            import builtins
            def signalled_print(*args, **kwargs):
                builtins.print(*args, **kwargs)
                if args and str(args[0]).startswith("start") and "test_a" in str(args[0]):
                    signal.raise_signal(signal.SIGTERM)
            run.print = signalled_print
            start = run.Unit.start
            def recorded_start(self, *args):
                try:
                    start(self, *args)
                finally:
                    if not self.listing and self.process is not None:
                        Path("launched").touch()
            run.Unit.start = recorded_start
        """)
        self.assertEqual(status, 128 + signal.SIGTERM, out)
        self.assertRegex(out, r"(?m)^start +test_a$")
        self.assertFalse((self.root / "launched").exists(), "test_a's child was launched: " + out)
        self.assertEqual(os.listdir(self.tmp), [])

    def test_a_run_interrupted_twice_ends_every_child(self):
        def first(run):
            run.terminate()
            self.wait_for("test_a.ending")

        self.interrupt("test_a", "test_b", before=first, on_term="signal.signal(signal.SIGTERM, lambda *_: "
                       "(here.with_suffix('.ending').touch(), time.sleep(1), os._exit(1)))")

    def test_a_child_keeps_an_import_path_that_lacks_the_script_folder(self):
        # PYTHONSAFEPATH (Python 3.11) leaves the script's folder out, so the first entry is another one.
        (self.root / "lib").mkdir()
        (self.root / "lib" / "only_on_pythonpath.py").touch()
        self.write("test_a.py", "import only_on_pythonpath\n" + textwrap.dedent(PASSING))
        with mock.patch.dict(os.environ, PYTHONSAFEPATH="1", PYTHONPATH=str(self.root / "lib")):
            status, out = self.run_suite()
        self.assertEqual(status, 0, out)

    def test_an_option_naming_no_module_is_refused(self):
        self.write("test_a.py", PASSING)
        for option in ("--split", "--alone"):
            status, out = self.run_suite(option, "test_gone")
            self.assertNotEqual(status, 0, out)
            self.assertIn("test_gone", out)

    def test_an_alone_module_shares_no_time_with_another(self):
        stamp = """
            import time, unittest
            from pathlib import Path
            class A(unittest.TestCase):
                def test_one(self):
                    start = time.time(); time.sleep(.3)
                    Path(__file__).with_suffix(".span").write_text("{} {}".format(start, time.time()))
        """
        for name in ("test_a.py", "test_b.py", "test_c.py"):
            self.write(name, stamp)
        status, out = self.run_suite("--alone", "test_b")
        self.assertEqual(status, 0, out)
        spans = {n: [float(x) for x in (self.suite / (n + ".span")).read_text().split()]
                 for n in ("test_a", "test_b", "test_c")}
        for other in ("test_a", "test_c"):
            self.assertTrue(spans["test_b"][0] >= spans[other][1] or spans["test_b"][1] <= spans[other][0], spans)

    def test_each_child_has_its_own_temporary_folder_removed_afterwards(self):
        source = """
            import tempfile, unittest
            from pathlib import Path
            class A(unittest.TestCase):
                def test_one(self):
                    self.assertFalse((Path(tempfile.gettempdir()) / "left").exists())
                    (Path(tempfile.gettempdir()) / "left").touch()
        """
        self.write("test_a.py", source)
        self.write("test_b.py", source)
        status, out = self.run_suite()
        self.assertEqual(status, 0, out)
        self.assertEqual(os.listdir(self.tmp), [])

    def test_a_package_suite_runs_from_its_top_level_folder(self):
        package = self.root / "pkg" / "tests"
        package.mkdir(parents=True)
        (self.root / "pkg" / "__init__.py").touch()
        (package / "__init__.py").touch()
        (package / "test_a.py").write_text(textwrap.dedent(PASSING))
        status, out = self.run_suite("-t", ".", start="pkg/tests")
        self.assertEqual(status, 0, out)
        self.assertIn("3 tests run, 3 discovered", out)

    # Tests of the handler's own ending of the children (docs/development.md, "Ending processes"). Each signals
    # only processes it started itself: a run or driver by its own Popen handle, and in a driver, run.py's kill
    # is a recorder that forwards a TERM or KILL only to a child that run started and has neither reaped nor is
    # reaping. In this process, run.py's kill, arm and clock are replaced, so no signal or timer is real.

    def own(self, run):
        """Make sure the run or driver this test started ends: its output is drained, so a run blocked writing it
        goes on to its own ending, and only if it still has not ended is it killed by its own handle."""
        def end():
            if run.poll() is None:
                try:
                    run.communicate(timeout=60)
                except subprocess.TimeoutExpired:
                    run.kill()
                    run.wait()
            if run.stdout and not run.stdout.closed:
                run.stdout.close()
        self.addCleanup(end)

    def wait_full(self, pipe):
        """Wait until the pipe the run writes to and nobody reads is full: at least 16384 bytes waiting (the
        smallest macOS pipe), unchanged across five reads 50 ms apart."""
        deadline = time.monotonic() + 20
        readings = []
        while True:
            waiting = struct.unpack("i", fcntl.ioctl(pipe.fileno(), termios.FIONREAD, b"\0\0\0\0"))[0]
            readings = (readings + [waiting])[-5:]
            if len(readings) == 5 and readings[0] >= 16384 and len(set(readings)) == 1:
                return
            self.assertLess(time.monotonic(), deadline, "the pipe never filled: {}".format(readings))
            time.sleep(.05)

    @staticmethod
    def unread(pipe):
        """The bytes waiting in a pipe, unread."""
        return struct.unpack("i", fcntl.ioctl(pipe.fileno(), termios.FIONREAD, b"\0\0\0\0"))[0]

    def assertEndsWithin(self, seconds, *modules):
        """Fails unless every module's process has ended (its lock is free) within seconds."""
        deadline = time.monotonic() + seconds
        for name in modules:
            with open(self.suite / (name + ".lock")) as lock:
                while True:
                    try:
                        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                        fcntl.flock(lock, fcntl.LOCK_UN)
                        break
                    except BlockingIOError:
                        if time.monotonic() > deadline:
                            self.fail("{}'s process still runs {} s after the interrupt".format(name, seconds))
                        time.sleep(.05)

    def write_waiting(self, name, body, size, *waits):
        """Write a module, padded to at least size bytes, whose one test first waits (bounded) for the given
        files in the suite, then runs body."""
        source = textwrap.dedent("""
            import time, unittest
            from pathlib import Path
            here = Path(__file__)
            class A(unittest.TestCase):
                def test_one(self):
                    deadline = time.monotonic() + 20
                    for name in {!r}:
                        while not here.with_name(name).exists():
                            self.assertLess(time.monotonic(), deadline, name + " never appeared")
                            time.sleep(.02)
        """).format(list(waits)) + textwrap.indent(textwrap.dedent(body), " " * 8)
        (self.suite / (name + ".py")).write_text(source + "\n# " + "p" * max(0, size - len(source)) + "\n")

    BIG = """
        print("x" * 2000000, flush=True)
        here.with_suffix(".big-done").touch()
        self.fail("big")
    """

    def driver(self, patch, jobs, grace=None):
        """Start run.py's main in a driver process (DRIVER, then patch) with -j jobs, its output an unread pipe.
        Only when grace is given is run.py's GRACE set to it; every other driver keeps the run's own figure."""
        if grace is not None:
            patch = "run.GRACE = {!r}\n".format(grace) + textwrap.dedent(patch)
        (self.root / "driver.py").write_text(textwrap.dedent(DRIVER) + textwrap.dedent(patch) + textwrap.dedent("""
            sys.argv = [sys.argv[1], "-s", "suite", "-j", "{}"]
            sys.exit(run.main())
        """.format(jobs)))
        run = subprocess.Popen([sys.executable, "driver.py", str(RUN)], cwd=self.root, stdout=subprocess.PIPE,
                               stderr=subprocess.STDOUT, env=dict(os.environ, TMPDIR=str(self.tmp)))
        self.own(run)
        return run

    def sent(self, number):
        path = self.root / "targets"
        return [name for name, sent in (json.loads(path.read_text()) if path.exists() else []) if sent == number]

    def targets(self):
        """The names the driver's recorder was given a TERM for."""
        return self.sent(signal.SIGTERM)

    def kills(self):
        """The names the driver's recorder was given a KILL for."""
        return self.sent(signal.SIGKILL)

    def itimer(self):
        """The driver's interval timer as it exited, recorded by DRIVER's atexit hook."""
        return json.loads((self.root / "itimer").read_text())

    def test_an_interrupt_while_the_run_is_blocked_printing_ends_every_child(self):
        # The handler runs inside a write blocked on a full pipe, where the loop's check does not: it must itself
        # send TERM to each running child. A second TERM changes neither the ending nor the exit status.
        self.write_hanging("test_a", "test_b")
        self.write_waiting("test_big", self.BIG, 2000)
        run = subprocess.Popen([sys.executable, str(RUN), "-s", "suite", "-j", "3"], cwd=self.root,
                               stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, env=dict(os.environ, TMPDIR=str(self.tmp)))
        self.own(run)
        for name in ("test_a.hung", "test_b.hung", "test_big.big-done"):
            self.wait_for(name)
        self.wait_full(run.stdout)
        run.terminate()  # the run this test started, and nothing else
        time.sleep(.1)
        run.terminate()
        self.assertEndsWithin(5, "test_a", "test_b")  # without reading: the run is still blocked
        out = run.communicate(timeout=30)[0].decode(errors="replace")
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, out[-2000:])
        self.assertEnded("test_a", "test_b")

    def test_an_interrupt_while_blocked_printing_spares_a_child_reaped_and_not_yet_printed(self):
        # Two children are found ended in one sweep; the first one's output blocks the run. The second has been
        # reaped, so its pid may belong to another process by now: the handler must send it nothing.
        if not hasattr(os, "waitid"):
            self.skipTest("os.waitid is missing on this platform and Python")
        self.write_hanging("test_a", "test_b")
        self.write_waiting("test_big", self.BIG, 3000, "test_a.hung", "test_b.hung")
        self.write_waiting("test_fast", "pass", 2000, "test_a.hung", "test_b.hung", "test_big.big-done")
        run = self.driver("""
            held = []
            poll = subprocess.Popen.poll
            def held_poll(self):
                # The first sweep after both hang waits, without reaping, until both test_big and test_fast exited.
                if not held and name_of(self) == "test_big" and all(
                        (suite / n).exists() for n in ("test_a.hung", "test_b.hung")):
                    held.append(True)
                    for popen in list(started.values()):
                        if name_of(popen) in ("test_big", "test_fast"):
                            os.waitid(os.P_PID, popen.pid, os.WEXITED | os.WNOWAIT)
                return poll(self)
            subprocess.Popen.poll = held_poll
            finish = run.Unit.finish
            def recorded_finish(self):
                if self.name == "test_big":
                    fast = [p for p in started.values() if name_of(p) == "test_fast"]
                    Path("one-sweep").write_text(str(bool(fast) and fast[0].returncode is not None))
                finish(self)
            run.Unit.finish = recorded_finish
        """, 4)
        for name in ("test_a.hung", "test_b.hung", "test_big.big-done"):
            self.wait_for(name)
        self.wait_full(run.stdout)
        run.terminate()  # the driver this test started, and nothing else
        self.assertEndsWithin(5, "test_a", "test_b")
        out = run.communicate(timeout=30)[0].decode(errors="replace")
        self.assertEqual((self.root / "one-sweep").read_text(), "True", "not ended in one sweep")
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, out[-2000:])
        self.assertEqual(sorted(self.targets()), ["test_a", "test_b"])
        self.assertEnded("test_a", "test_b")

    def test_an_interrupt_between_a_reap_and_its_status_spares_that_child(self):
        # CPython's poll reaps the child, then sets returncode: a handler in between sees a running child whose
        # pid is already free. The driver signals at exactly that point, for a test child, once the other hangs.
        self.write_hanging("test_hang")
        self.write_waiting("test_fast", "pass", 0, "test_hang.hung")
        run = self.driver("""
            handle = getattr(subprocess.Popen, "_handle_exitstatus", None)
            if handle is None:
                sys.exit(97)
            def signalled_handle(self, *args, **kwargs):
                if not Path("fired").exists() and name_of(self) == "test_fast" and (suite / "test_hang.hung").exists():
                    Path("fired").touch()
                    signal.raise_signal(signal.SIGTERM)
                return handle(self, *args, **kwargs)
            subprocess.Popen._handle_exitstatus = signalled_handle
        """, 2)
        out = run.communicate(timeout=40)[0].decode(errors="replace")
        if run.returncode == 97:
            self.skipTest("Popen._handle_exitstatus is missing on this Python")
        self.assertTrue((self.root / "fired").exists(), out)
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, out)
        self.assertEqual(self.targets(), ["test_hang"], out)
        self.assertEnded("test_hang")

    def test_an_interrupt_inside_a_poll_after_a_child_ended_prints_no_result(self):
        # In one sweep test_fast's poll returns its status, then the signal arrives inside test_hang's poll: the
        # handler must skip test_hang, being polled, and the run must stop before test_fast's result line, so no
        # write stands between that skip and a check.
        self.write_hanging("test_hang")
        self.write_waiting("test_fast", "pass", 2000, "test_hang.hung")
        run = self.driver("""
            handle = subprocess.Popen._handle_exitstatus
            fast_ended = []
            def recorded_handle(self, *args, **kwargs):
                result = handle(self, *args, **kwargs)
                if name_of(self) == "test_fast":
                    fast_ended.append(True)
                return result
            subprocess.Popen._handle_exitstatus = recorded_handle
            class Tripping:
                def __init__(self, lock, popen): self.lock, self.popen = lock, popen
                def acquire(self, *args):
                    got = self.lock.acquire(*args)
                    if got and fast_ended and not Path("fired").exists() and name_of(self.popen) == "test_hang":
                        Path("fired").touch()
                        signal.raise_signal(signal.SIGTERM)
                    return got
                def release(self): self.lock.release()
                def __enter__(self): self.acquire(); return self
                def __exit__(self, *exc): self.release()
            tripped_init = subprocess.Popen.__init__
            def tripping_init(self, *args, **kwargs):
                tripped_init(self, *args, **kwargs)
                self._waitpid_lock = Tripping(self._waitpid_lock, self)
            subprocess.Popen.__init__ = tripping_init
        """, 2)
        out = run.communicate(timeout=40)[0].decode(errors="replace")
        self.assertTrue((self.root / "fired").exists(), out)
        self.assertEqual(re.findall(r"(?m)^start +(test_\w+)$", out), ["test_fast", "test_hang"], out)
        self.assertNotRegex(out, r"(?m)^(ok|FAIL) .*test_fast$")
        self.assertNotIn("test_hang", self.targets())
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, out)
        self.assertEnded("test_hang")

    def test_an_interrupted_run_kills_a_child_ignoring_term_before_printing_any_output(self):
        # The interrupted run's own printing may block on a full pipe: every child is told to end, and killed
        # GRACE seconds after the interrupt, before any output is printed. test_a, the larger file, starts and is
        # printed first.
        self.write_hanging("test_a", on_term="print('x' * 2000000, flush=True)  # " + "p" * 300, sleep=120)
        self.write_hanging("test_b", on_term="signal.signal(signal.SIGTERM, signal.SIG_IGN)", sleep=120)
        run = subprocess.Popen([sys.executable, str(RUN), "-s", "suite", "-j", "2"], cwd=self.root,
                               stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, env=dict(os.environ, TMPDIR=str(self.tmp)))
        self.own(run)
        self.wait_for("test_a.hung")
        self.wait_for("test_b.hung")
        run.terminate()  # the run this test started, and nothing else
        self.assertEndsWithin(20, "test_b")
        out = run.communicate(timeout=30)[0].decode(errors="replace")
        self.assertEqual(re.findall(r"(?m)^start +(test_[ab])$", out), ["test_a", "test_b"])
        self.assertEqual(run.returncode, 128 + signal.SIGTERM)
        self.assertEnded("test_a", "test_b")

    def test_a_run_started_with_sigchld_ignored_still_reads_each_exit_status(self):
        # An ignored SIGCHLD makes the kernel reap each child as it exits, so its status is lost (poll reads 0)
        # and its pid is freed. Linux keeps it ignored across exec; macOS drops the auto-reaping at exec, so the
        # driver ignores it in run.py's own process instead. It sends no signal.
        self.write("test_a.py", """
            import atexit, os, unittest
            class A(unittest.TestCase):
                def test_one(self): atexit.register(os._exit, 3)
        """)
        status, out = self.drive("""
            signal.signal(signal.SIGCHLD, signal.SIG_IGN)
        """)
        self.assertEqual(status, 1, out)
        self.assertIn("exit status 3", out)

    def load_run(self):
        """run.py loaded in this process, its arm a recorder (self.arms), so no real timer is ever set here."""
        spec = importlib.util.spec_from_file_location("run_under_test", RUN)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        self.arms = []
        module.arm = lambda which, seconds: self.arms.append((which, seconds))
        return module

    def test_the_handler_sends_no_pid_outside_its_bounds_and_survives_a_failing_kill(self):
        # In this process, with no child: os.kill itself is replaced before run.py is loaded, so no pid here can
        # reach the kernel, and run.py's kill is a recorder.
        with mock.patch.object(os, "kill", side_effect=AssertionError("a real kill")) as real:
            run = self.load_run()
            calls = []

            def recorder(pid, number):
                calls.append((pid, number))
                if pid == 4243:
                    raise ProcessLookupError(pid)
                if pid == 4244:
                    raise OverflowError(pid)

            run.kill = recorder

            def unit(pid, reaped=False):
                return types.SimpleNamespace(process=types.SimpleNamespace(pid=pid), reaped=reaped)

            run.RUNNING = [unit(pid) for pid in (0, 1, -1, 2 ** 31, 2 ** 32 + 1, True, "5", 5.0)] + [
                unit(4242, reaped=True), types.SimpleNamespace(process=None, reaped=False)]
            run.interrupted(signal.SIGTERM, None)
            self.assertEqual(calls, [])
            run.RUNNING = [unit(4243), unit(4244), unit(4245)]
            run.interrupted(signal.SIGHUP, None)
            self.assertEqual(calls, [(4243, signal.SIGTERM), (4244, signal.SIGTERM), (4245, signal.SIGTERM)])
            self.assertEqual(run.INTERRUPTED, [signal.SIGTERM])

            # From the finally's terminate on, a unit is never the handler's, whatever its poll said.
            ended = run.Unit("test_x", "test_x.py")
            ended.process = mock.Mock(pid=4246)
            ended.process.poll.return_value = None
            ended.terminate()
            self.assertTrue(ended.reaped)
            ended.process.terminate.assert_called_once_with()
            calls.clear()
            run.RUNNING = [ended]
            run.interrupted(signal.SIGTERM, None)
            self.assertEqual(calls, [])
            self.assertEqual(self.arms, [(signal.ITIMER_REAL, run.GRACE)])
            real.assert_not_called()

    def fake_clock(self, run, start=0.0):
        """Replace run.py's clock with one that moves only when a test or a fake wait moves it."""
        now = [start]
        run.clock = lambda: now[0]
        return now

    def recording_kill(self, run):
        calls = []
        run.kill = lambda pid, number: calls.append((pid, number))
        return calls

    @staticmethod
    def unit(pid, reaped=False):
        return types.SimpleNamespace(process=types.SimpleNamespace(pid=pid), reaped=reaped)

    def test_on_alarm_kills_only_after_an_interrupt_and_with_the_same_guards(self):
        # The SIGALRM handler sends KILL, by exact pid, only once the run was interrupted, and never to a unit that
        # may have been reaped, a pid out of bounds, or a process it never started.
        with mock.patch.object(os, "kill", side_effect=AssertionError("a real kill")) as real:
            run = self.load_run()
            calls = []

            def recorder(pid, number):
                calls.append((pid, number))
                if pid == 4243:
                    raise ProcessLookupError(pid)

            run.kill = recorder
            run.RUNNING = [self.unit(4242), self.unit(4243), self.unit(4244)]
            run.on_alarm(signal.SIGALRM, None)  # a stray SIGALRM, no interrupt yet
            self.assertEqual(calls, [])
            run.INTERRUPTED.append(signal.SIGHUP)
            run.RUNNING = [self.unit(pid) for pid in (0, 1, -1, 2 ** 31, 2 ** 32 + 1, True, "5", 5.0)] + [
                self.unit(4242, reaped=True), types.SimpleNamespace(process=None, reaped=False)]
            run.on_alarm(signal.SIGALRM, None)
            self.assertEqual(calls, [])
            run.RUNNING = []
            run.on_alarm(signal.SIGALRM, None)
            self.assertEqual(calls, [])
            run.RUNNING = [self.unit(4243), self.unit(4244)]
            run.on_alarm(signal.SIGALRM, None)
            self.assertEqual(calls, [(4243, signal.SIGKILL), (4244, signal.SIGKILL)])
            self.assertEqual(run.INTERRUPTED, [signal.SIGHUP])  # the alarm never changes the run's status
            self.assertEqual(self.arms, [])
            real.assert_not_called()

    def test_send_sends_only_term_or_kill(self):
        run = self.load_run()
        calls = self.recording_kill(run)
        run.RUNNING = [self.unit(4242)]
        for number in (0, signal.SIGHUP, signal.SIGINT, signal.SIGALRM, -1):
            run.send(number)
        self.assertEqual(calls, [])

    def test_the_first_interrupt_arms_the_timer_once_and_fixes_the_deadline(self):
        run = self.load_run()
        calls = self.recording_kill(run)
        now = self.fake_clock(run, 1.0)
        run.RUNNING = [self.unit(4242)]
        run.interrupted(signal.SIGTERM, None)
        now[0] = 4.0
        run.interrupted(signal.SIGINT, None)
        self.assertEqual(calls, [(4242, signal.SIGTERM), (4242, signal.SIGTERM)])
        self.assertEqual(self.arms, [(signal.ITIMER_REAL, run.GRACE)])
        self.assertEqual(run.FIRST_AT, 1.0)
        self.assertEqual(run.INTERRUPTED, [signal.SIGTERM])

    def test_a_failing_timer_or_clock_stops_no_term(self):
        for broken in ("arm", "clock"):
            with self.subTest(broken):
                run = self.load_run()
                calls = self.recording_kill(run)

                def raiser(*args):
                    raise OSError("broken " + broken)

                setattr(run, broken, raiser)
                run.RUNNING = [self.unit(4242), self.unit(4243)]
                run.interrupted(signal.SIGTERM, None)  # raises nothing
                self.assertEqual(calls, [(4242, signal.SIGTERM), (4243, signal.SIGTERM)])
                if broken == "clock":
                    self.assertIsNone(run.FIRST_AT)
                    self.assertEqual(self.arms, [(signal.ITIMER_REAL, run.GRACE)])

    def test_the_deadline_is_grace_after_the_first_signal_or_after_now(self):
        run = self.load_run()
        now = self.fake_clock(run, 5.0)
        self.assertEqual(run.deadline(), 5.0 + run.GRACE)  # not interrupted (a closed reader): from now
        run.INTERRUPTED.append(signal.SIGTERM)
        run.FIRST_AT = 0.0
        now[0] = 0.6 * run.GRACE  # the reader resumed mid-grace
        self.assertEqual(run.deadline(), run.GRACE)
        run.FIRST_AT = None  # the clock failed in the handler
        self.assertEqual(run.deadline(), 0.6 * run.GRACE + run.GRACE)

    def test_stop_waits_only_the_remainder_of_one_shared_deadline(self):
        run = self.load_run()
        now = self.fake_clock(run)
        waits = []

        class Process:
            def __init__(self):
                self.killed = False

            def wait(self, timeout=None):
                if timeout is not None:
                    waits.append(timeout)
                    now[0] += timeout
                    raise subprocess.TimeoutExpired("child", timeout)

            def kill(self):
                self.killed = True

        units = [run.Unit("test_{}".format(n), "test_{}.py".format(n)) for n in "ab"]
        for unit in units:
            unit.process = Process()
        until = 0.0 + run.GRACE
        for unit in units:
            unit.stop(until)
        self.assertEqual(waits, [run.GRACE, 0])
        self.assertTrue(all(unit.process.killed for unit in units))

    def test_the_ending_computes_the_deadline_once_before_its_term_round(self):
        # One deadline for every child, fixed before the first terminate: a deadline taken per child would let k
        # children ignoring TERM add up to k graces.
        tree = ast.parse(RUN.read_text())
        run_units = next(node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == "run_units")
        ending = next(node for node in ast.walk(run_units) if isinstance(node, ast.Try) and node.finalbody)
        final = ast.Module(body=ending.finalbody, type_ignores=[])
        calls = [node for node in ast.walk(final) if isinstance(node, ast.Call)]
        deadlines = [node.lineno for node in calls if isinstance(node.func, ast.Name) and node.func.id == "deadline"]
        terminates = [node.lineno for node in calls if isinstance(node.func, ast.Attribute)
                      and node.func.attr == "terminate"]
        self.assertEqual(len(deadlines), 1)
        self.assertTrue(terminates and deadlines[0] < min(terminates))

    def test_run_units_cancels_the_timer_even_with_nothing_running(self):
        run = self.load_run()
        self.recording_kill(run)
        run.INTERRUPTED.append(signal.SIGTERM)
        run.run_units([], 1, None, None)
        self.assertEqual(self.arms, [(signal.ITIMER_REAL, 0)])

    def test_a_run_never_interrupted_arms_no_timer(self):
        self.write("test_a.py", PASSING)
        run = self.load_run()
        self.recording_kill(run)
        run.print = lambda *args, **kwargs: None
        unit = run.Unit("test_a", "test_a.py")
        with tempfile.TemporaryDirectory() as work:
            run.run_units([unit], 1, types.SimpleNamespace(start=str(self.suite), top=None), work)
        self.assertIsNone(unit.problem, unit.output)
        self.assertEqual([seconds for _, seconds in self.arms if seconds], [])

    def test_grace_is_positive(self):
        # setitimer with 0 cancels instead of arming.
        self.assertGreater(self.load_run().GRACE, 0)

    def test_a_child_ignoring_term_is_killed_while_the_run_is_blocked_printing(self):
        # The run is blocked writing to a pipe nobody reads, so no check runs: only the timer the handler armed can
        # KILL a child that ignores TERM. The run must still be blocked, its pipe unread, when that child ends.
        self.write_hanging("test_a", on_term="signal.signal(signal.SIGTERM, signal.SIG_IGN)")
        self.write_waiting("test_big", self.BIG, 2000, "test_a.hung")
        run = self.driver("", 2, grace=1.0)
        for name in ("test_a.hung", "test_big.big-done"):
            self.wait_for(name)
        self.wait_full(run.stdout)
        full = self.unread(run.stdout)
        run.terminate()  # the driver this test started, and nothing else
        self.assertEndsWithin(15, "test_a")
        self.assertIsNone(run.poll())
        self.assertEqual(self.unread(run.stdout), full)
        self.assertEqual(self.kills(), ["test_a"])
        out = run.communicate(timeout=30)[0].decode(errors="replace")
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, out[-2000:])
        self.assertNotIn("parallel-tests: ok", out)
        self.assertEqual(self.itimer(), [0.0, 0.0])  # consistency only: the one-shot timer has fired
        self.assertEnded("test_a")

    def test_the_timer_kills_only_children_the_run_started(self):
        self.write_hanging("test_a", on_term="signal.signal(signal.SIGTERM, signal.SIG_IGN)")
        self.write_hanging("test_b")
        self.write_waiting("test_big", self.BIG, 3000, "test_a.hung", "test_b.hung")
        run = self.driver("", 3, grace=1.0)
        for name in ("test_a.hung", "test_b.hung", "test_big.big-done"):
            self.wait_for(name)
        self.wait_full(run.stdout)
        run.terminate()  # the driver this test started, and nothing else
        self.assertEndsWithin(15, "test_a", "test_b")
        self.assertIsNone(run.poll())
        out = run.communicate(timeout=30)[0].decode(errors="replace")
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, out[-2000:])
        # The driver has exited, so it is no longer rewriting its targets file.
        self.assertEqual(sorted(self.targets()), ["test_a", "test_b"])
        self.assertIn("test_a", self.kills())
        self.assertLessEqual(set(self.kills()), {"test_a", "test_b"})
        self.assertEnded("test_a", "test_b")

    def test_eight_children_ignoring_term_are_all_killed_in_one_grace(self):
        # A sanity check of the wiring, upper bound only: one shared deadline, not one grace per child.
        names = ["test_{}".format(n) for n in "abcdefgh"]
        self.write_hanging(*names, on_term="signal.signal(signal.SIGTERM, signal.SIG_IGN)")
        run = self.driver("", 8, grace=1.0)
        for name in names:
            self.wait_for(name + ".hung")
        began = time.monotonic()
        run.terminate()  # the driver this test started, and nothing else
        out = run.communicate(timeout=60)[0].decode(errors="replace")
        self.assertLess(time.monotonic() - began, 5, out[-2000:])
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, out[-2000:])
        self.assertEnded(*names)

    def test_a_stray_sigalrm_before_any_interrupt_kills_nothing(self):
        self.write_waiting("test_a", "pass", 0, "release")
        self.write_waiting("test_started", "here.with_name('started').touch()", 0)
        run = self.driver("", 2)
        self.wait_for("started")
        run.send_signal(signal.SIGALRM)  # the driver this test started, by its own handle
        (self.suite / "release").touch()
        out = run.communicate(timeout=30)[0].decode(errors="replace")
        self.assertEqual(run.returncode, 0, out)
        self.assertEqual(self.kills(), [])

    def stray_timer_run(self, trigger):
        """Run a suite in a driver that raises TERM where trigger(text) is true of a printed line, and return the
        status, the output and the driver's interval timer as it exited."""
        status, out = self.drive("""
            import atexit, builtins, json
            atexit.register(lambda: Path("itimer").write_text(json.dumps(signal.getitimer(signal.ITIMER_REAL))))
            def signalled_print(*args, **kwargs):
                builtins.print(*args, **kwargs)
                if args and ({})(str(args[0])):
                    signal.raise_signal(signal.SIGTERM)
            run.print = signalled_print
        """.format(trigger))
        return status, out, json.loads((self.root / "itimer").read_text())

    def test_an_interrupt_while_parent_prints_its_findings_leaves_no_timer(self):
        self.write("test_a.py", PASSING)
        (self.suite / "sub").mkdir()
        self.write("sub/__init__.py", "")
        self.write("sub/test_c.py", PASSING)
        status, out, itimer = self.stray_timer_run("lambda text: text.startswith('discovered but not run')")
        self.assertEqual(status, 128 + signal.SIGTERM, out)
        self.assertEqual(itimer, [0.0, 0.0], out)

    def test_an_interrupt_during_the_summary_leaves_no_timer(self):
        self.write("test_a.py", PASSING)
        status, out, itimer = self.stray_timer_run("lambda text: text.startswith('parallel-tests: ')")
        self.assertEqual(status, 128 + signal.SIGTERM, out)
        self.assertEqual(itimer, [0.0, 0.0], out)

    def test_an_interrupt_as_the_default_actions_come_back_leaves_no_timer(self):
        # A first signal during main's flush or the loop that puts the default actions back still reaches the
        # handler and arms a timer; the cancel after that loop clears it.
        self.write("test_a.py", PASSING)
        status, out = self.drive("""
            import atexit, json
            atexit.register(lambda: Path("itimer").write_text(json.dumps(signal.getitimer(signal.ITIMER_REAL))))
            real, fired = signal.signal, []
            def tripping(number, handler):
                if number == signal.SIGTERM and handler is signal.SIG_DFL and not fired:
                    fired.append(True)
                    signal.raise_signal(signal.SIGTERM)
                return real(number, handler)
            signal.signal = tripping
        """)
        self.assertEqual(status, 128 + signal.SIGTERM, out)
        self.assertEqual(json.loads((self.root / "itimer").read_text()), [0.0, 0.0], out)

    def test_run_py_has_one_kill_call_site_and_it_is_send(self):
        calls = signal_sites(RUN.read_text())
        self.assertEqual(calls.kills, ["send"])
        self.assertEqual(calls.sends, [("interrupted", "signal.SIGTERM"), ("on_alarm", "signal.SIGKILL")])
        self.assertEqual(calls.send_defs, 1)
        self.assertEqual(calls.values, [])
        self.assertEqual((calls.os_kill, calls.bound, calls.rebound), (1, 1, []))
        self.assertEqual(calls.forbidden, [])
        self.assertEqual(calls.ends, [])

    def test_the_call_site_test_catches_each_other_way_to_signal(self):
        planted = {
            "attribute call": "import os\ndef f(p): os.kill(p, 15)\n",
            "renamed module": "import os as o\ndef f(p): o.kill(p, 15)\n",
            "value": "def f(p): g = kill\n",
            "getattr": "import os\ndef f(p): getattr(os, 'kill')(p, 15)\n",
            "terminate": "def f(p): p.terminate()\n",
            "kill on an object": "def f(p): p.kill()\n",
            "terminate as a value": "def f(p): g = p.terminate\n",
            "alias of os.kill": "import os\nkill = sig = os.kill\ndef f(): sig(0, 15)\n",
            "alias under another name": "import os\nk = os.kill\nkill = k\n",
            "kill redefined": "import os\nkill = os.kill\ndef kill(p, n): pass\n",
            "kill rebound in a function": "import os\nkill = os.kill\ndef f():\n    global kill\n    kill = print\n",
            "kill imported": "import os\nkill = os.kill\nfrom x import y as kill\n",
            "pidfd_send_signal": "import signal\ndef f(fd): signal.pidfd_send_signal(fd, 15)\n",
            "pidfd_open": "import os\ndef f(p): return os.pidfd_open(p)\n",
            "kill in a shell string": "import os\ndef f(): os.system('kill -TERM 0')\n",
            "kill in a shell=True string": "import subprocess\ndef f(): subprocess.run('kill -9 -1', shell=True)\n",
            "kill by path in a list": "import subprocess\ndef f(): subprocess.run(['/bin/kill', '0'])\n",
            "kill after a separator": "import os\ndef f(): os.system('true; kill 0')\n",
            "kill in a quoted sh -c": "import os\ndef f(): os.system('sh -c \"kill 0\"')\n",
            "kill in a bash -c list": "import subprocess\ndef f(): subprocess.run(['bash', '-c', \"'kill -9 -1'\"])\n",
            "kill in a backtick": "import os\ndef f(): os.system('echo `kill 0`')\n",
            "kill bound by except": "import os\nkill = os.kill\ntry:\n    pass\nexcept OSError as kill:\n    pass\n",
            "kill bound by a match capture": "import os\nkill = os.kill\nmatch 1:\n    case kill:\n        pass\n",
            "kill bound by a match as": "import os\nkill = os.kill\nmatch 1:\n    case 1 as kill:\n        pass\n",
            "pkill shell-out": "import subprocess\ndef f(): subprocess.run(['pkill', 'x'])\n",
            "killall in a shell string": "import os\ndef f(): os.system('killall x')\n",
            "kill called outside send": SEND_SHAPE + "def f(p): kill(p, 15)\n",
            "send of 0": SEND_SHAPE + "def interrupted(s, f): send(0)\n",
            "send of a variable": SEND_SHAPE + "def interrupted(s, f): send(s)\n",
            "send of HUP": SEND_SHAPE + "def interrupted(s, f): send(signal.SIGHUP)\n",
            "send of KILL from the interrupt handler": SEND_SHAPE + "def interrupted(s, f): send(signal.SIGKILL)\n",
            "send as a value": SEND_SHAPE + "def f():\n    g = send\n    g(0)\n",
            "send in a partial": SEND_SHAPE + "import functools\ndef f(): functools.partial(send, 0)()\n",
            "send by getattr": SEND_SHAPE + "import sys\ndef f(): getattr(sys.modules[__name__], 'send')(0)\n",
            "send defined twice": SEND_SHAPE + "def send(signum): pass\n",
            "send defined in a function": (SEND_SHAPE.replace("def send", "def g")
                                           + "def f():\n    def send(n): kill(1, n)\n"),
            "send imported": SEND_SHAPE + "from x import y as send\n",
            "send rebound by global": SEND_SHAPE + "def f():\n    global send\n    send = print\n",
            "send as an argument": SEND_SHAPE + "def f(send): pass\n",
        }
        for name, source in planted.items():
            with self.subTest(name):
                calls = signal_sites(source)
                self.assertTrue(unexpected(calls), name)

    def test_the_call_site_test_passes_the_one_legitimate_shape(self):
        calls = signal_sites(SEND_SHAPE + "def interrupted(s, f): send(signal.SIGTERM)\n"
                             "def on_alarm(s, f): send(signal.SIGKILL)\n")
        self.assertEqual((calls.kills, calls.values, calls.os_kill, calls.forbidden, calls.ends, calls.rebound),
                         (["send"], [], 1, [], [], []))
        self.assertEqual(calls.sends, [("interrupted", "signal.SIGTERM"), ("on_alarm", "signal.SIGKILL")])
        self.assertFalse(unexpected(calls))


# The one legitimate send: the only kill(pid, signum) call, at module level.
SEND_SHAPE = "import os, signal\nkill = os.kill\ndef send(signum):\n    kill(1234, signum)\n"

DRIVER = """
    import importlib.util, json, os, signal, subprocess, sys
    from pathlib import Path
    suite = Path("suite")
    spec = importlib.util.spec_from_file_location("run", sys.argv[1])
    run = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(run)
    # Every child this run starts, by pid; the pids being polled or waited for; and every pid run.py's kill was
    # given, as [module name, signal number]. The recorder forwards a TERM or a KILL only to a child started here
    # whose status is not read and that is not being reaped right now.
    started, busy, sent = {}, set(), []
    def name_of(popen):
        args = list(popen.args)
        return None if "--list" in args else args[args.index("--pattern") + 1][:-len(".py")]
    init = subprocess.Popen.__init__
    def recorded_init(self, *args, **kwargs):
        init(self, *args, **kwargs)
        started[self.pid] = self
    subprocess.Popen.__init__ = recorded_init
    def flagged(method):
        def call(self, *args, **kwargs):
            busy.add(self.pid)
            try:
                return method(self, *args, **kwargs)
            finally:
                if self.returncode is None:
                    busy.discard(self.pid)
        return call
    subprocess.Popen.poll = flagged(subprocess.Popen.poll)
    subprocess.Popen.wait = flagged(subprocess.Popen.wait)
    real_kill = os.kill
    def recorder(pid, number):
        popen = started.get(pid)
        sent.append([name_of(popen) if popen is not None else repr(pid), number])
        Path("targets").write_text(json.dumps(sent))
        if (popen is not None and type(pid) is int and pid > 1 and pid not in busy and popen.returncode is None
                and number in (signal.SIGTERM, signal.SIGKILL)):
            real_kill(pid, number)
    run.kill = recorder
    # The run's interval timer as the driver exits: (0.0, 0.0) once nothing is left pending.
    import atexit
    atexit.register(lambda: Path("itimer").write_text(json.dumps(signal.getitimer(signal.ITIMER_REAL))))
"""


if __name__ == "__main__":
    unittest.main()
