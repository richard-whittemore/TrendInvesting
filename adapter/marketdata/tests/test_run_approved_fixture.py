"""The first run's Run approval the operator tool writes (cmd/operator/testdata/run-approved.json)
is read by the data job from the engine's log (ADR 0015, ADR 0027). Only the first-run form is held here,
where the previous log and its hash are empty and no incident is in force: a fresh run's values are not.
Synthetic data only; no network."""
import json
import re
import unittest
from pathlib import Path

from marketdata import tidata

REPO = Path(__file__).resolve().parents[3]
FIXTURE = REPO / "cmd" / "operator" / "testdata" / "run-approved.json"
GO_VERSION = int(re.search(r"^const OperatorRunApprovedSchemaVersion uint32 = (\d+)$",
                           (REPO / "internal" / "event" / "operator_run_approved.go").read_text(), re.M).group(1))


class RunApprovedFixture(unittest.TestCase):
    def test_the_data_job_reads_the_holdings_of_the_approval_the_tool_writes(self):
        held = tidata._Holdings("synthetic.log")
        held.groups = 1
        held.keep([(2, "input", {"id": "operator-run-approved:first-run", "type": tidata.RUN_APPROVED,
                                 "schema_version": GO_VERSION, "recorded_at": "2026-10-17T14:30:05Z",
                                 "payload": json.loads(FIXTURE.read_text())})])
        self.assertEqual(held.held(), ("AAA", "BBB"))


if __name__ == "__main__":
    unittest.main()
