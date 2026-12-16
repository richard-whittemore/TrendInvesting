"""The Run approval the operator tool writes (cmd/operator/testdata/run-approved.json)
is read by the data job from the engine's log (ADR 0015, ADR 0027).
Synthetic data only; no network."""
import json
import unittest
from pathlib import Path

from marketdata import kinds, tidata

FIXTURE = Path(__file__).resolve().parents[3] / "cmd" / "operator" / "testdata" / "run-approved.json"


class RunApprovedFixture(unittest.TestCase):
    def test_the_data_job_reads_the_holdings_the_tool_writes(self):
        payload = json.loads(FIXTURE.read_text())
        self.assertIn(8, kinds.RUN_APPROVED_VERSIONS)
        self.assertEqual({"AAA", "BBB"}, tidata._positions("fixture.log", 2, payload["starting_book"]["positions"]))


if __name__ == "__main__":
    unittest.main()
