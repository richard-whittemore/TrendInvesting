"""The manual's "Current versions" table states what the code runs (docs/manual/README.md; AGENTS.md rule 8).

Each row's version value is read from docs/manual/README.md and compared with
the constant that defines it: the Go schema versions, the adapter's
configuration schema, the pins in deploy/versions.env and .go-version. A
version bumped without the table fails here. A row with no check, or a label
that repeats, also fails. The words around a version (the history in a label,
a parenthetical) are not compared.
"""
import json
import re
import unittest
from pathlib import Path

repo = Path(__file__).resolve().parents[3]


def parse_go_const(text, name):
    """The value of Go constant name in text: a quoted string or an unsigned integer, then at most a comment."""
    m = re.search(r"^\s*(?:const\s+)?" + re.escape(name) + r"\s+(?:uint32\s+)?=\s+\"?([0-9][0-9.]*)\"?\s*(?://.*)?$", text, re.M)
    if not m:
        raise AssertionError("{} not found as a plain version value".format(name))
    return m.group(1)


def go_const(path, name):
    return parse_go_const((repo / path).read_text(), name)


def marks_version(cell):
    """The whole number after "marks: " in a versions cell."""
    m = re.search(r"marks: (\d+)\b", cell)
    if not m:
        raise AssertionError("no 'marks: N' in {!r}".format(cell))
    return m.group(1)


def parse_py_const(text, name):
    """The value of Python constant name in text: an unsigned integer, then at most a comment."""
    m = re.search(r"^" + re.escape(name) + r"\s*=\s*(\d+)\s*(?:#.*)?$", text, re.M)
    if not m:
        raise AssertionError("{} not found as a plain version value".format(name))
    return m.group(1)


def py_const(path, name):
    return parse_py_const((repo / path).read_text(), name)


def pin(name):
    m = re.search(r"^" + name + r"=(\S+)$", (repo / "deploy/versions.env").read_text(), re.M)
    if not m:
        raise AssertionError("{} not in deploy/versions.env".format(name))
    return m.group(1)


def example_snapshot_version(name):
    """account_snapshot_version in deploy/etc/adapters/<name>.json.example as text, or None when the key is absent."""
    config = json.loads((repo / "deploy/etc/adapters/{}.json.example".format(name)).read_text())
    return None if "account_snapshot_version" not in config else str(config["account_snapshot_version"])


def parse_table(text):
    """The versions table's rows in text: first cell to last cell. A repeated first cell is an error."""
    start = text.index("**Current versions**")
    rows = {}
    for line in text[start:].splitlines()[1:]:
        if line.startswith("## "):
            break
        if line.startswith("|") and not line.startswith("| ---") and not line.startswith("| What"):
            cells = [c.strip() for c in line.strip().strip("|").split(" | ")]
            if cells[0] in rows:
                raise AssertionError("versions row repeated: {!r}".format(cells[0]))
            rows[cells[0]] = cells[-1]
    return rows


def table():
    return parse_table((repo / "docs/manual/README.md").read_text())


# The first words of every row the tests below compare; a row matching none is unchecked.
CHECKED_ROWS = (
    "Target-weight rules", "Margin reading", "Record of a refused venue report",
    "Record of a venue report counted before the engine failed", "IBKR broker snapshot", "Account snapshot",
    "Target-weight configuration schema", "Decision record", "Fresh-run approval",
    "Cash movement", "IB Gateway", "IBKR TWS API", "IBC", "Go",
)


def unchecked_rows(rows):
    return [k for k in rows if not any(k.startswith(p) for p in CHECKED_ROWS)]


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
        self.assertEqual(go_const("internal/targetweight/handler.go", "BoostRulesVersion"),
                         self.first_token("Target-weight rules"))
        # Momentum has its own rules version (ADR 0016); the same row names it.
        momentum = go_const("internal/targetweight/handler.go", "MomentumRulesVersion")
        self.assertIn("Momentum {} ".format(momentum), row(self.rows, "Target-weight rules"))

    def test_broker_snapshot_and_mark(self):
        cell = row(self.rows, "IBKR broker snapshot")
        self.assertEqual(go_const("internal/event/target_weight_safety.go", "BrokerSnapshotReadAtVersion"), cell.split()[0])
        self.assertEqual(go_const("internal/event/target_weight_inputs.go", "MarkRecordedEvidenceVersion"), cell.split()[0])
        self.assertEqual(go_const("internal/event/target_weight_inputs.go", "MarkRecordedContractVersion"), marks_version(cell))

    def test_margin_reading(self):
        self.assertEqual(go_const("internal/event/margin_reading.go", "MarginReadingSchemaVersion"),
                         row(self.rows, "Margin reading"))

    def test_refused_venue_report(self):
        self.assertEqual(go_const("internal/event/input_refused.go", "InputRefusedSchemaVersion"),
                         row(self.rows, "Record of a refused venue report"))
        self.assertEqual(go_const("internal/event/input_refused.go", "InputProcessingFailedVersion"),
                         row(self.rows, "Record of a venue report counted before the engine failed"))

    def test_account_snapshot(self):
        """Every version the cell states is derived from code: the Go constants, the example configurations, Boost's read list."""
        cell = row(self.rows, "Account snapshot")
        m = re.match(r"(\d+) for Boost\. .*?: (\d+) for the Traditional IRA .*?; (\d+) when IBKR gives no settled cash\), "
                     r"(\d+) for the Roth IRA .*?; (\d+) when IBKR gives no settled cash\)\. Boost's engine also reads (\d+),", cell)
        self.assertTrue(m, cell)
        stated = dict(zip(("boost", "trad", "trad_no_settled", "roth", "roth_no_settled", "boost_engine_also"), m.groups()))
        positions = go_const("internal/event/target_weight_inputs.go", "AccountSnapshotPositionsVersion")
        cash = go_const("internal/event/target_weight_ira_inputs.go", "AccountSnapshotCashVersion")
        expected = {
            "boost": positions,
            "trad": go_const("internal/event/target_weight_ira_inputs.go", "AccountSnapshotFractionalCashVersion"),
            "trad_no_settled": go_const("internal/event/target_weight_ira_inputs.go", "AccountSnapshotFractionalUnavailableSettledCashVersion"),
            # Both IRAs run D7-F (ADR 0026, "Note (2026-12-23): D7-L is retired").
            "roth": go_const("internal/event/target_weight_ira_inputs.go", "AccountSnapshotFractionalCashVersion"),
            "roth_no_settled": go_const("internal/event/target_weight_ira_inputs.go", "AccountSnapshotFractionalUnavailableSettledCashVersion"),
            "boost_engine_also": cash,
        }
        self.assertEqual(expected, stated)
        # The example configurations set what the cell says each account writes; Boost's sets none, so the adapter's default.
        self.assertEqual(expected["trad"], example_snapshot_version("trad-ira"))
        self.assertEqual(expected["roth"], example_snapshot_version("roth-ira"))
        self.assertIsNone(example_snapshot_version("boost"))
        config = (repo / "adapter/ibkr/config.py").read_text()
        self.assertEqual(1, config.count('"account_snapshot_version": kinds.ACCOUNT_SNAPSHOT[1],'), "the adapter's default")
        written = (repo / "adapter/marketdata/kinds.py").read_text()
        for name, version in (("ACCOUNT_SNAPSHOT", positions),
                              ("ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH", expected["trad_no_settled"])):
            m = re.search(r"^" + name + r" = \(\"account\.snapshot\", (\d+)\)", written, re.M)
            self.assertTrue(m, name)
            self.assertEqual(version, m.group(1), name)
        # Boost's engine reads the cash version as well as the positions version.
        handler = (repo / "internal/targetweight/handler.go").read_text()
        self.assertRegex(handler, r"var boostSnapshotVersions = \[\]uint32\{event\.AccountSnapshotPositionsVersion, event\.AccountSnapshotCashVersion\}")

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

    def test_every_row_has_a_check(self):
        self.assertEqual([], unchecked_rows(self.rows))

    def test_pins(self):
        self.assertEqual(pin("GATEWAY_BUILD"), row(self.rows, "IB Gateway"))
        self.assertEqual(pin("TWSAPI_VERSION"), row(self.rows, "IBKR TWS API"))
        self.assertEqual(pin("IBC_VERSION"), row(self.rows, "IBC"))
        self.assertEqual((repo / ".go-version").read_text().strip(), row(self.rows, "Go"))


class ParserEdges(unittest.TestCase):
    """The readers fail closed on a value that only starts like the constant's."""

    def test_go_const_rejects_a_value_with_a_suffix(self):
        with self.assertRaises(AssertionError):
            parse_go_const('const RulesVersion = "1.35.0-rc1"\n', "RulesVersion")

    def test_go_const_rejects_an_expression(self):
        with self.assertRaises(AssertionError):
            parse_go_const("const X uint32 = 6 + 4\n", "X")

    def test_go_const_accepts_a_trailing_comment(self):
        self.assertEqual("10", parse_go_const("const X uint32 = 10 // was 9\n", "X"))

    def test_go_const_accepts_a_quoted_string(self):
        self.assertEqual("1.35.0", parse_go_const('\tRulesVersion = "1.35.0"\n', "RulesVersion"))

    def test_py_const_rejects_an_expression(self):
        with self.assertRaises(AssertionError):
            parse_py_const("SCHEMA_VERSION = 7 + 1\n", "SCHEMA_VERSION")

    def test_py_const_accepts_a_trailing_comment(self):
        self.assertEqual("7", parse_py_const("SCHEMA_VERSION = 7  # was 6\n", "SCHEMA_VERSION"))

    def test_marks_version_is_the_whole_number(self):
        self.assertEqual("3", marks_version("2 (an IRA's marks: 3, with their IBKR contract)"))
        self.assertEqual("30", marks_version("2 (an IRA's marks: 30, with their IBKR contract)"))

    def test_marks_version_missing_is_an_error(self):
        with self.assertRaises(AssertionError):
            marks_version("2")

    def test_duplicate_first_cell_is_an_error(self):
        text = "**Current versions**\n\n| What | Version |\n| --- | --- |\n| Go | 1 |\n| Go | 2 |\n"
        with self.assertRaises(AssertionError):
            parse_table(text)

    def test_row_without_a_check_is_named(self):
        self.assertEqual(["Brand new schema"], unchecked_rows({"Go": "1", "Brand new schema": "1"}))


if __name__ == "__main__":
    unittest.main()
