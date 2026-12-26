"""The steps Boost's message gives for settling a refused stream file.

A firing of the data job lists the run's files when it starts and writes the
next one from the session after the last it listed, so a file moved out while
it runs leaves a next file that skips the moved one's sessions, which the
adapter would deliver (adapter/marketdata/tests/test_boost_move_window.py).
Boost's steps therefore stop the job's timer and wait for a running job to end
before the move, as the IRA's do (docs/manual/market-data.md, "What happens to
the file"). Synthetic files only; nothing here reaches IBKR.
"""
import tempfile
import unittest
from pathlib import Path

from delivery import StreamRefused, read_stream

RUN = "engine"


class BoostSettleStepsTest(unittest.TestCase):
    def refused(self):
        with tempfile.TemporaryDirectory() as d:
            path = Path(d, "streams", "boost", RUN, "boost-2027-01-14.jsonl")
            path.parent.mkdir(parents=True)
            path.write_text("{not json\n")
            with self.assertRaises(StreamRefused) as caught:
                read_stream(str(path), RUN, "hash", "version")
        return str(caught.exception)

    def test_the_timer_is_stopped_and_a_running_job_waited_for_before_the_move_then_started_again(self):
        said = self.refused()
        steps = ["sudo systemctl stop ti-data.timer",
                 "systemctl is-active ti-data.service",
                 "move the file out of the run's stream folder",
                 "sudo systemctl start ti-data.service",
                 "sudo systemctl start ti-data.timer",
                 "sudo systemctl start ti-adapter-boost"]
        at = [said.find(step) for step in steps]
        self.assertNotIn(-1, at, said)
        self.assertEqual(at, sorted(at), "the steps are given in this order: " + said)
        for part in ("keep it", "never edit it", "inactive", "failed"):
            self.assertIn(part, said)
        for wrong in ("ti-data@", "ti-adapter@", "manifest.json"):
            self.assertNotIn(wrong, said)


if __name__ == "__main__":
    unittest.main()
