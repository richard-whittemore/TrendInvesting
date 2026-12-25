"""Boost's refused file moved out while a firing of the data job is still running.

The job lists the run's files when it starts, re-checks each against its
recordings, then writes the next file from the session after the last one it
listed (tidata.run). The adapter checks only that a file's first session is
after the last one it delivered (adapter/ibkr/delivery.py, its _read_batch
through engine_log.check_follows). So a file moved out between the re-check
and the write leaves a next file the adapter accepts, and the moved file's
sessions are never read: why Boost's steps stop the timer and wait for a
running job before the move (docs/manual/market-data.md, "What happens to the
file"). Synthetic data only; no network.
"""
import datetime as dt
import shutil
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from marketdata import engine_log, kinds, nyse_calendar, tidata
from marketdata.tests.test_tidata import BASE, RUN, WARM, Job, after_settle

D = dt.date


class MoveDuringARunningJobTest(unittest.TestCase):
    def test_a_file_moved_after_the_jobs_recheck_leaves_a_next_file_the_adapter_would_take(self):
        with tempfile.TemporaryDirectory() as root, tempfile.TemporaryDirectory() as kept:
            job = Job(root)
            self.assertEqual(job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())[0], 0)
            self.assertEqual(job.main(after_settle(D(2026, 3, 16)))[0], 0)
            # The adapter delivered the warm-up and refused the 16th's file.
            refused = job.stream_dir() / "boost-2026-03-16.jsonl"
            verify = tidata._verify

            def recheck_then_move(*args, **kw):
                verify(*args, **kw)
                shutil.move(str(refused), str(Path(kept, refused.name)))

            with mock.patch.object(tidata, "_verify", recheck_then_move):
                status, _, err = job.main(after_settle(D(2026, 3, 17)))
            self.assertEqual(status, 0, err)
            self.assertFalse(refused.exists())
            next_file = job.stream_dir() / "boost-2026-03-17.jsonl"
            read = engine_log.read_stream(str(next_file), next_file.name, RUN, "hash-boost", "boost/r1/test", kinds,
                                          nyse_calendar, lambda envelope: None)
            # The next file starts after the moved one, so the 16th is in no file the engine will read.
            self.assertEqual(read.first, D(2026, 3, 17))
            # The adapter's check of a file against the last session it delivered passes: it would deliver it.
            engine_log.check_follows(read.first, WARM)
            # The job's next firing does notice the gap, but only once the adapter may have delivered the file.
            status, _, err = job.main(after_settle(D(2026, 3, 18)))
            self.assertEqual(status, 1)
            self.assertIn(str(next_file), err)


if __name__ == "__main__":
    unittest.main()
