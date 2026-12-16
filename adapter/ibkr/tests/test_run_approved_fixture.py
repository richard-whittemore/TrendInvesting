"""The Run approval the operator tool writes (cmd/operator/testdata/run-approved.json)
is read by the IBKR adapter's book basis from the engine's log (ADR 0015,
ADR 0027). Synthetic data only; no network."""
import json
import sys
import unittest
from decimal import Decimal
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from book_basis import _book

FIXTURE = Path(__file__).resolve().parents[3] / "cmd" / "operator" / "testdata" / "run-approved.json"


class RunApprovedFixture(unittest.TestCase):
    def test_the_adapter_reads_the_starting_book_the_tool_writes(self):
        payload = json.loads(FIXTURE.read_text())
        self.assertEqual(({"AAA": 10, "BBB": 5}, Decimal("1000.5"), ""), _book(payload, "fixture.log"))


if __name__ == "__main__":
    unittest.main()
