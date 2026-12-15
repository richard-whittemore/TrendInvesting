"""The thread guard itself: an uncaught exception on a thread fails the test that started it."""
import sys
import threading
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from thread_guard import fail_on_thread_exceptions


class ThreadGuardTests(unittest.TestCase):
    def run_guarded(self, target):
        """The result of one guarded test which runs target on a thread of its own, and the hook it ran under."""
        hooks = []

        class Guarded(unittest.TestCase):
            def runTest(self):
                fail_on_thread_exceptions(self)
                hooks.append(threading.excepthook)
                thread = threading.Thread(target=target)
                thread.start()
                thread.join()

        result = unittest.TestResult()
        Guarded().run(result)
        return result, hooks[0]

    def test_an_uncaught_exception_on_a_thread_fails_the_test_and_names_it(self):
        def die():
            raise ValueError("synthetic thread failure")

        result, _ = self.run_guarded(die)
        self.assertEqual((len(result.failures), result.errors), (1, []))
        self.assertIn("ValueError: synthetic thread failure", result.failures[0][1])

    def test_a_thread_which_ends_normally_passes(self):
        result, _ = self.run_guarded(lambda: None)
        self.assertTrue(result.wasSuccessful())

    def test_the_hook_before_the_test_is_put_back_pass_or_fail(self):
        before = threading.excepthook
        for target in (lambda: None, lambda: 1 / 0):
            with self.subTest(target=target):
                _, during = self.run_guarded(target)
                self.assertIsNot(during, before)
                self.assertIs(threading.excepthook, before)


if __name__ == "__main__":
    unittest.main()
