"""The Run approvals the operator tool writes for a first run and a fresh run (cmd/operator/testdata/run-approved.json
and run-approved-fresh.json) are read by the IBKR adapter's readers of the engine's log: the run chain, and, for the
first run's, the Flex reader's first-run recognition and the book basis (ADR 0015, ADR 0027). The adapter reads no
incident in force, so none is held here. Synthetic data only; no network."""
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
from relay import ResolveRefused, run_chain  # noqa: E402

REPO = Path(__file__).resolve().parents[3]
FIXTURE = REPO / "cmd" / "operator" / "testdata" / "run-approved.json"
FRESH = FIXTURE.with_name("run-approved-fresh.json")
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

    def test_the_run_chain_reads_the_previous_log_and_hash_a_fresh_runs_approval_names(self):
        approval = json.loads(FRESH.read_text())
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "synthetic.log"
            LoggedEngine(str(Path(directory) / "run-1.log"))  # another log than the approval's, under its name
            LoggedEngine(str(path), approval=approval, approval_version=GO_VERSION)
            chain = run_chain(str(path))
            self.assertEqual(approval, next(chain)[2])
            with self.assertRaisesRegex(ResolveRefused, "names run-1.log with final record hash "
                                        "'sha256:6ce56dbf92a5f469ba30cca2092e2ea98b07e11f843dbc08029fdef356e55eff', but"):
                next(chain)


if __name__ == "__main__":
    unittest.main()
