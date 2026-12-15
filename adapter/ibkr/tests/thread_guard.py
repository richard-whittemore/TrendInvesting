"""A test fails when a thread it started dies of an exception nobody caught.

Python only prints such an exception, so the test would pass. A test module
that starts threads, its own or the adapter's, calls fail_on_thread_exceptions
in its setUp.
"""
import threading
import traceback


def fail_on_thread_exceptions(test):
    """Fail test if any thread raises uncaught before its cleanups end; the hook before it is put back.

    Call it first in setUp: cleanups run last in, first out, so the check
    then runs after every cleanup that joins a thread. A thread still
    running when the test ends is out of its reach: join it in the test.
    The hook is process-wide, so a thread that outlives its test can fail a
    later guarded test; the message names the thread.
    """
    raised = []

    def record(args):
        raised.append("{}:\n{}".format(
            args.thread.name if args.thread is not None else "a thread",
            "".join(traceback.format_exception(args.exc_type, args.exc_value, args.exc_traceback))))

    def check():
        threading.excepthook = before
        if raised:
            test.fail("uncaught exception in " + "\n".join(raised))

    before = threading.excepthook
    threading.excepthook = record
    test.addCleanup(check)
