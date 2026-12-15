"""The manual's "Current versions" table states what the code runs (docs/manual/README.md; AGENTS.md rule 8).

Each row is read from docs/manual/README.md and compared with the constant that
defines it: the Go schema versions, the adapter's configuration schema, the pins
in deploy/versions.env and .go-version. A version bumped without the table
fails here, so the table cannot drift.
"""
import re
import unittest
from pathlib import Path

repo = Path(__file__).resolve().parents[3]


def go_const(path, name):
    """The value of Go constant name in path (a quoted string or an unsigned integer)."""
    text = (repo / path).read_text()
    m = re.search(r"^\s*(?:const\s+)?" + re.escape(name) + r"\s+(?:uint32\s+)?=\s+\"?([0-9][0-9.]*)\"?", text, re.M)
    if not m:
        raise AssertionError("{} not found in {}".format(name, path))
    return m.group(1)


def py_const(path, name):
    m = re.search(r"^" + re.escape(name) + r"\s*=\s*(\d+)", (repo / path).read_text(), re.M)
    if not m:
        raise AssertionError("{} not found in {}".format(name, path))
    return m.group(1)


def pin(name):
    m = re.search(r"^" + name + r"=(\S+)$", (repo / "deploy/versions.env").read_text(), re.M)
    if not m:
        raise AssertionError("{} not in deploy/versions.env".format(name))
    return m.group(1)


def table():
    """The versions table's rows: first cell to second cell."""
    text = (repo / "docs/manual/README.md").read_text()
    start = text.index("**Current versions**")
    rows = {}
    for line in text[start:].splitlines()[1:]:
        if line.startswith("## "):
            break
        if line.startswith("|") and not line.startswith("| ---") and not line.startswith("| What"):
            cells = [c.strip() for c in line.strip().strip("|").split(" | ")]
            rows[cells[0]] = cells[-1]
    return rows


def row(rows, prefix):
    found = [v for k, v in rows.items() if k.startswith(prefix)]
    if len(found) != 1:
        raise AssertionError("expected one versions row starting {!r}, found {}".format(prefix, len(found)))
    return found[0]


class ManualVersionsTable(unittest.TestCase):
    def setUp(self):
        self.rows = table()

    def first_token(self, prefix):
        return row(self.rows, prefix).split()[0]

    def test_rules_version(self):
        self.assertEqual(go_const("internal/targetweight/handler.go", "RulesVersion"),
                         self.first_token("Target-weight rules"))

    def test_broker_snapshot_and_mark(self):
        cell = row(self.rows, "IBKR broker snapshot")
        self.assertEqual(go_const("internal/event/target_weight_safety.go", "BrokerSnapshotReadAtVersion"), cell.split()[0])
        self.assertEqual(go_const("internal/event/target_weight_inputs.go", "MarkRecordedEvidenceVersion"), cell.split()[0])
        self.assertIn("marks: " + go_const("internal/event/target_weight_inputs.go", "MarkRecordedContractVersion"), cell)

    def test_account_snapshot(self):
        cell = row(self.rows, "Account snapshot")
        boost = go_const("internal/event/target_weight_inputs.go", "AccountSnapshotPositionsVersion")
        ira = go_const("internal/event/target_weight_ira_inputs.go", "AccountSnapshotCashVersion")
        self.assertTrue(cell.startswith("{} for Boost; {} for an IRA".format(boost, ira)), cell)

    def test_configuration_schema(self):
        code = go_const("internal/event/target_weight_configuration.go", "TargetWeightConfigurationSchemaVersion")
        self.assertEqual(py_const("adapter/ibkr/engine_config.py", "SCHEMA_VERSION"), code)
        self.assertEqual(code, self.first_token("Target-weight configuration schema"))

    def test_decision_record(self):
        self.assertEqual(go_const("internal/event/target_weight_decisions.go", "TargetsDecidedSchemaVersion"),
                         self.first_token("Decision record"))

    def test_fresh_run_approval(self):
        self.assertEqual(go_const("internal/event/operator_run_approved.go", "OperatorRunApprovedSchemaVersion"),
                         row(self.rows, "Fresh-run approval"))

    def test_cash_movement(self):
        self.assertEqual(go_const("internal/event/cash_movement.go", "CashMovementTransferVersion"),
                         row(self.rows, "Cash movement"))

    def test_pins(self):
        self.assertEqual(pin("GATEWAY_BUILD"), row(self.rows, "IB Gateway"))
        self.assertEqual(pin("TWSAPI_VERSION"), row(self.rows, "IBKR TWS API"))
        self.assertEqual(pin("IBC_VERSION"), row(self.rows, "IBC"))
        self.assertEqual((repo / ".go-version").read_text().strip(), row(self.rows, "Go"))


if __name__ == "__main__":
    unittest.main()
