"""The first run's Run approval the operator tool writes (cmd/operator/testdata/run-approved.json)
is read by the IBKR adapter's readers of the engine's log: the run chain, the Flex reader's first-run
recognition and the book basis (ADR 0015, ADR 0027). Only the first-run form is held here, where
the previous log and its hash are empty and no incident is in force: a fresh run's values are not. Synthetic data only; no network."""
import json
import re
import sys
import tempfile
import unittest
from datetime import datetime, timezone
from decimal import Decimal
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import flex  # noqa: E402
from book_basis import _book  # noqa: E402
from engine_double import LoggedEngine  # noqa: E402
from relay import run_chain  # noqa: E402

REPO = Path(__file__).resolve().parents[3]
FIXTURE = REPO / "cmd" / "operator" / "testdata" / "run-approved.json"
GO_VERSION = int(re.search(r"^const OperatorRunApprovedSchemaVersion uint32 = (\d+)$",
                           (REPO / "internal" / "event" / "operator_run_approved.go").read_text(), re.M).group(1))


class RunApprovedFixture(unittest.TestCase):
    def payload(self):
        return json.loads(FIXTURE.read_text())

    def test_the_book_basis_reads_the_starting_book_the_tool_writes(self):
        self.assertEqual(({"AAA": 10, "BBB": 5}, Decimal("1000.5"), ""), _book(self.payload(), "fixture.log"))

    def test_the_run_chain_and_the_flex_reader_take_it_as_a_first_runs_approval(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "synthetic.log"
            LoggedEngine(str(path), approval=self.payload(), approval_version=GO_VERSION)
            chain = list(run_chain(str(path)))
            self.assertEqual([self.payload()], [approval for _, _, approval in chain])
            approved_at, snapshots = flex.read_chain(str(path))
            self.assertEqual((datetime(2026, 10, 17, 14, 30, 5, tzinfo=timezone.utc), []), (approved_at, snapshots))


if __name__ == "__main__":
    unittest.main()
