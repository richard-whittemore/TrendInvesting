"""The Run approvals the operator tool writes for a first run and a fresh run (cmd/operator/testdata/run-approved.json
and run-approved-fresh.json) are read by the data job from the engine's log (ADR 0015, ADR 0027). The data job
reads no incident in force, so none is held here. Synthetic data only; no network."""
import json
import re
import unittest
from pathlib import Path

from marketdata import tidata

REPO = Path(__file__).resolve().parents[3]
FIXTURE = REPO / "cmd" / "operator" / "testdata" / "run-approved.json"
FRESH = FIXTURE.with_name("run-approved-fresh.json")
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

    def test_the_data_job_reads_the_previous_log_and_hash_a_fresh_runs_approval_names(self):
        held = tidata._Holdings("synthetic.log")
        held.groups = 1
        held.keep([(2, "input", {"id": "operator-run-approved:fresh-run", "type": tidata.RUN_APPROVED,
                                 "schema_version": GO_VERSION, "recorded_at": "2026-10-17T14:30:05Z",
                                 "payload": json.loads(FRESH.read_text())})])
        self.assertEqual(held.inherit, (
            "run-1.log", "sha256:12b994854900a224371853978dc0912a7d4d73c9ac7817b1d0194ae194659465"))


if __name__ == "__main__":
    unittest.main()
