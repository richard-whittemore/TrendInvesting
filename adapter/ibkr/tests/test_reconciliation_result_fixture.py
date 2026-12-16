"""The reconciliation results the engine's tests journal (internal/targetweight/testdata/wire) are read by the
book basis, which counts the cash of a matched or explained result with cash compared and no other (ADR 0019,
"Explained means"; ADR 0015). Synthetic data only; no network."""
import json
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from book_basis import RECONCILIATION_RESULT_TYPE, _explained_cash  # noqa: E402
from relay import LOG_DECISION, LOG_INPUT  # noqa: E402

WIRE = Path(__file__).resolve().parents[3] / "internal" / "targetweight" / "testdata" / "wire"
LATER = "reconciliation:later"


def group_of(name):
    """A committed group as the log reader yields it: a later input, then the decision the fixture holds.

    The group's own input is not the one the result names, so a result counts for that input only if its
    input_id is read (ADR 0019, amended 2026-10-21).
    """
    record = json.loads((WIRE / name).read_text())
    assert record["type"] == RECONCILIATION_RESULT_TYPE
    return [(None, LOG_INPUT, {"id": LATER, "payload": {}}),
            (None, LOG_DECISION, {"type": record["type"], "payload": record["payload"]})]


class ReconciliationResultFixtures(unittest.TestCase):
    def test_a_matched_result_with_cash_compared_counts_for_the_input_it_names(self):
        self.assertEqual({"reconciliation:1"}, _explained_cash([group_of("reconciliation-result-matched.json")]))

    def test_an_unexplained_result_counts_for_nothing(self):
        self.assertEqual(set(), _explained_cash([group_of("reconciliation-result.json")]))


if __name__ == "__main__":
    unittest.main()
