"""Tests of run.py: a unittest suite run one module (or class) to a process passes only when every discovered
test ran once and passed (docs/development.md, "Parallel Python suites"). Each test runs run.py on a small suite
it writes itself."""
import fcntl
import os
import re
import signal
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import time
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

    def write_hanging(self, *modules, on_term=""):
        """Write modules whose one test hangs (first doing on_term), marking it with a .hung file and holding a
        .lock file's lock until its process ends."""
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
                        time.sleep(30)
            """.format(on_term))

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


if __name__ == "__main__":
    unittest.main()
