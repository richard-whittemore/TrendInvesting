"""The Flex cash-movement reader (flex.py): IBKR's Cash Transactions read into the instance's own ledger.

ADR 0007 (a deposit or withdrawal is an account.cash-movement), ADR 0015
(version 2 carries IBKR's transaction ID) and ADR 0019 (the cash-drift
check stays the cross-check). Every statement here is synthetic: a made-up
account, amounts and IDs, never a real statement. No network: the Flex Web
Service is a fake that answers from the files in testdata/flex.
"""
import errno
import fcntl
import os
import http.server
import io
import json
import re
import sys
import tempfile
import threading
import unittest
import unittest.mock
from contextlib import nullcontext
from datetime import date, datetime, timezone
from decimal import Decimal, localcontext
from pathlib import Path

tests_dir = Path(__file__).resolve().parent
adapter_dir = tests_dir.parent
repo = adapter_dir.parents[1]
for p in (str(tests_dir), str(adapter_dir)):
    if p not in sys.path:
        sys.path.insert(0, p)

import flex
from cli import main
from engine_double import LoggedEngine, final_hash, run_approval
from fake_tws import ACCOUNT, OTHER_ACCOUNT
from test_delivery import commit
from thread_guard import fail_on_thread_exceptions

FLEX = tests_dir / "testdata" / "flex"
TESTDATA = tests_dir / "testdata"
TOKEN = "synthetic-token-000111"
QUERY = "123456"


def fixture(name):
    return (FLEX / name).read_bytes()


class FakeFlex:
    """IBKR's Flex Web Service as a fake: SendRequest answers send, each GetStatement the next of statements.

    Each answer is a file name in testdata/flex, or the bytes themselves."""

    def __init__(self, send="send_ok.xml", statements=("statement.xml",)):
        self.send, self.statements, self.calls = send, list(statements), []

    def __call__(self, url, params):
        self.calls.append((url, dict(params)))
        if url == flex.SEND_REQUEST_URL:
            return fixture(self.send)
        answer = self.statements.pop(0)
        return answer if isinstance(answer, bytes) else fixture(answer)


class FakeClock:
    """A steady clock that sleep moves on, so a reading's waits take no real time."""

    def __init__(self):
        self.now, self.slept = 1000.0, []

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.slept.append(seconds)
        self.now += seconds


class TimedFlex(FakeFlex):
    """FakeFlex that notes the clock's time of every request, and answers a SendRequest from sends, in turn."""

    def __init__(self, clock, sends=None, **kwargs):
        super().__init__(**kwargs)
        self.clock, self.times, self.sends = clock, [], list(sends or [])

    def __call__(self, url, params):
        self.times.append(self.clock())
        if url == flex.SEND_REQUEST_URL and self.sends:
            self.calls.append((url, dict(params)))
            return fixture(self.sends.pop(0))
        return super().__call__(url, params)


def assert_within_rate(test, times):
    """Every request at least a second after the one before, and never more than 10 in any 60 seconds."""
    for before, after in zip(times, times[1:]):
        test.assertGreaterEqual(after - before, flex.MIN_REQUEST_GAP)
    for n, start in enumerate(times):
        test.assertLessEqual(len([t for t in times[n:] if t < start + 60]), flex.REQUESTS_PER_MINUTE)


def snapshot(engine, ident, as_of, net_liquidation):
    """A Boost account snapshot (account.snapshot version 3) committed to engine's durable log."""
    commit(engine, ident, kind="account.snapshot", version=3, payload={
        "account_id": ACCOUNT, "as_of": as_of, "net_liquidation": net_liquidation, "currency": "USD",
        "positions": [{"instrument_id": "SPY", "quantity": 20}]})


class ParseTests(unittest.TestCase):
    def test_every_detail_posting_is_read_and_typed(self):
        statement = flex.parse_statement(fixture("statement.xml"), ACCOUNT)
        self.assertEqual(statement.account_id, ACCOUNT)
        got = [(p.transaction_id, p.kind, p.ibkr_type, p.amount, p.currency) for p in statement.postings]
        self.assertEqual(got, [
            ("900000101", flex.TRANSFER, "Deposits/Withdrawals", Decimal("2500"), "USD"),
            ("900000102", flex.TRANSFER, "Deposits/Withdrawals", Decimal("-400.50"), "USD"),
            ("900000103", flex.DIVIDEND, "Dividends", Decimal("12.34"), "USD"),
            ("900000104", flex.INTEREST_PAID, "Broker Interest Paid", Decimal("-3.21"), "USD"),
            ("900000105", flex.INTEREST_RECEIVED, "Broker Interest Received", Decimal("0.42"), "USD"),
            ("900000106", flex.COMMISSION, "Commission Adjustments", Decimal("-1.00"), "USD"),
            ("900000107", flex.FEE, "Other Fees", Decimal("-10"), "USD"),
        ], "the SUMMARY row repeats the detail rows and is not read")

    def test_a_posting_is_dated_in_new_york(self):
        deposit, withdrawal = flex.parse_statement(fixture("statement.xml"), ACCOUNT).postings[:2]
        self.assertEqual(deposit.as_of, datetime(2027, 1, 14, 5, 0, tzinfo=timezone.utc),
                         "a date alone is the start of that New York day")
        self.assertEqual(withdrawal.as_of, datetime(2027, 1, 15, 15, 15, tzinfo=timezone.utc))

    def test_a_statement_for_another_account_is_refused_without_naming_either(self):
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.parse_statement(fixture("other_account.xml"), ACCOUNT)
        self.assertIn("not this instance's account", str(caught.exception))
        self.assertNotIn("DU0000999", str(caught.exception))
        self.assertNotIn(ACCOUNT, str(caught.exception))

    def test_a_row_naming_another_account_is_refused(self):
        xml = fixture("statement.xml").replace(b'accountId="DU0000001" currency="USD" type="Dividends"',
                                               b'accountId="DU0000998" currency="USD" type="Dividends"')
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.parse_statement(xml, ACCOUNT)
        self.assertIn("another account", str(caught.exception))

    def test_a_statement_with_no_cash_section_is_refused(self):
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.parse_statement(fixture("no_cash_section.xml"), ACCOUNT)
        self.assertIn("Cash Transactions", str(caught.exception))

    def test_an_empty_cash_section_is_a_period_with_nothing_posted(self):
        self.assertEqual(flex.parse_statement(fixture("empty_cash_section.xml"), ACCOUNT).postings, [])

    def test_a_malformed_statement_is_refused(self):
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.parse_statement(fixture("truncated.xml"), ACCOUNT)
        self.assertIn("not XML", str(caught.exception))
        for bad, why in ((b'amount="2500"', b'amount="lots"'), (b'transactionID="900000101" ', b""),
                         (b'dateTime="20270114"', b'dateTime="2027-01-14"'),
                         (b'currency="USD" type="Deposits/Withdrawals" dateTime="20270114"',
                          b'currency="" type="Deposits/Withdrawals" dateTime="20270114"')):
            with self.subTest(bad=bad, why=why):
                with self.assertRaises(flex.StatementRefused):
                    flex.parse_statement(fixture("statement.xml").replace(bad, why, 1), ACCOUNT)

    def test_amounts_require_ascii_decimal_text_before_conversion(self):
        for original in (b'amount="2500"', b'amount="-10"', b'amount="12.34"'):
            for amount in ("_0_", "1_2", " 0", "-1 ", "０", "1e_2"):
                with self.subTest(original=original, amount=amount):
                    xml = fixture("statement.xml").replace(original, f'amount="{amount}"'.encode())
                    with self.assertRaisesRegex(flex.StatementRefused, "amount"):
                        flex.parse_statement(xml, ACCOUNT)
        for amount in ("+2.50E+3", "-.25e-1", "0."):
            xml = fixture("statement.xml").replace(b'amount="2500"', f'amount="{amount}"'.encode())
            self.assertEqual(flex.parse_statement(xml, ACCOUNT).postings[0].amount, Decimal(amount))

    def test_a_row_without_its_date_and_time_is_refused(self):
        # dateTime is the only field the reader dates a posting by; a report date or settle date is not when it moved.
        xml = fixture("statement.xml").replace(b'dateTime="20270114" amount="2500"', b'date="20270114" amount="2500"')
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.parse_statement(xml, ACCOUNT)
        self.assertIn("900000101", str(caught.exception))

    def test_a_transaction_id_twice_is_refused(self):
        xml = fixture("statement.xml").replace(b'transactionID="900000102"', b'transactionID="900000101"')
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.parse_statement(xml, ACCOUNT)
        self.assertIn("900000101", str(caught.exception))

    def test_a_service_answer_in_place_of_a_statement_is_refused(self):
        with self.assertRaises(flex.StatementRefused):
            flex.parse_statement(fixture("send_ok.xml"), ACCOUNT)


class ServiceTests(unittest.TestCase):
    def setUp(self):
        fail_on_thread_exceptions(self)

    def test_send_request_then_get_statement_at_version_3(self):
        service = FakeFlex()
        self.assertEqual(flex.fetch_statement(TOKEN, QUERY, get=service, sleep=lambda s: None),
                         fixture("statement.xml"))
        (send, send_params), (get, get_params) = service.calls
        self.assertEqual((send, send_params), (flex.SEND_REQUEST_URL, {"t": TOKEN, "q": QUERY, "v": "3"}))
        self.assertEqual((get, get_params), (
            "https://ndcdyn.interactivebrokers.com/AccountManagement/FlexWebService/GetStatement",
            {"t": TOKEN, "q": "1111111111", "v": "3"}))

    def test_a_rejected_token_is_named_by_its_code_and_never_quoted(self):
        service = FakeFlex(send="send_expired.xml")
        with self.assertRaises(flex.FlexRejected) as caught:
            flex.fetch_statement(TOKEN, QUERY, get=service, sleep=lambda s: None)
        self.assertEqual(caught.exception.code, "1012")
        self.assertIn("Token has expired", str(caught.exception))
        self.assertIn("token expired: generate a new one with that account's paper login", str(caught.exception))
        self.assertNotIn("token expired", str(flex.FlexRejected("1015", "invalid token")))
        self.assertNotIn(TOKEN, str(caught.exception))
        self.assertEqual(len(service.calls), 1, "no statement is asked for on a rejected token")

    def test_a_busy_service_is_unavailable_not_rejected(self):
        with self.assertRaises(flex.FlexUnavailable) as caught:
            flex.fetch_statement(TOKEN, QUERY, get=FakeFlex(send="send_busy.xml"), sleep=lambda s: None)
        self.assertEqual(caught.exception.code, "1009")

    def test_a_statement_still_generating_is_asked_for_again(self):
        clock = FakeClock()
        service = FakeFlex(statements=("get_in_progress.xml", "get_in_progress.xml", "statement.xml"))
        self.assertEqual(flex.fetch_statement(TOKEN, QUERY, get=service, sleep=clock.sleep, monotonic=clock),
                         fixture("statement.xml"))
        # The rate's own wait (a second after SendRequest) comes first; the generation waits after each poll.
        self.assertEqual([s for s in clock.slept if s == flex.GENERATION_WAIT], [flex.GENERATION_WAIT] * 2)

    def test_a_statement_still_generating_is_polled_within_ibkrs_rate_limits(self):
        # IBKR's Flex Web Service: at most 1 request a second and 10 a minute per token (SendRequest), every
        # GetStatement poll counted.
        clock = FakeClock()
        service = TimedFlex(clock, statements=["get_in_progress.xml"] * 25 + ["statement.xml"])
        flex.fetch_statement(TOKEN, QUERY, get=service, sleep=clock.sleep, monotonic=clock)
        assert_within_rate(self, service.times)

    def test_a_clock_stepping_back_never_makes_a_wait_longer_than_a_minute(self):
        clock = FakeClock()
        pacer = flex._Pacer(clock.sleep, clock)
        pacer.wait()
        clock.now -= 100000  # the steady clock should never do this; a wait must still stay bounded
        pacer.wait()
        for _ in range(12):
            pacer.wait()
        self.assertTrue(all(0 <= s <= 60 for s in clock.slept), clock.slept)

    def test_a_clock_jumping_forward_makes_no_wait_and_never_a_negative_one(self):
        clock = FakeClock()
        pacer = flex._Pacer(clock.sleep, clock)
        pacer.wait()
        clock.now += 100000
        pacer.wait()
        self.assertEqual(clock.slept, [])

    def test_a_statement_that_never_finishes_is_unavailable(self):
        service = FakeFlex(statements=["get_in_progress.xml"] * flex.GENERATION_ATTEMPTS)
        with self.assertRaises(flex.FlexUnavailable) as caught:
            flex.fetch_statement(TOKEN, QUERY, get=service, sleep=lambda s: None)
        self.assertEqual(caught.exception.code, "1019")

    def test_the_token_goes_to_ibkr_only(self):
        def get(url, params):
            calls.append(url)
            return fixture("send_ok.xml").replace(b"ndcdyn.interactivebrokers.com", b"example.org")
        calls = []
        with self.assertRaises(flex.FlexUnavailable) as caught:
            flex.fetch_statement(TOKEN, QUERY, get=get, sleep=lambda s: None)
        self.assertEqual(calls, [flex.SEND_REQUEST_URL])
        self.assertNotIn(TOKEN, str(caught.exception))

    def test_a_redirect_is_never_followed(self):
        # The token rides in the query string, so a redirect would re-send it to wherever the Location names.
        hits = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                hits.append(self.path)
                if self.path.startswith("/elsewhere"):
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(b"followed")
                    return
                self.send_response(302)
                # A fixed target carrying the token, as a redirect re-sending the query string would.
                self.send_header("Location", "/elsewhere?t=" + TOKEN)
                self.end_headers()

            def log_message(self, *args):
                pass

        server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        self.addCleanup(server.server_close)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.shutdown)
        with self.assertRaises(OSError):
            flex._get("http://127.0.0.1:{}/statement".format(server.server_port), {"t": TOKEN})
        self.assertEqual([h.split("?")[0] for h in hits], ["/statement"], "the redirect's target was never asked")

    def test_a_network_failure_is_unavailable_and_never_quotes_the_token(self):
        def get(url, params):
            raise OSError("connection refused for t={}".format(params["t"]))
        with self.assertRaises(flex.FlexUnavailable) as caught:
            flex.fetch_statement(TOKEN, QUERY, get=get, sleep=lambda s: None)
        self.assertNotIn(TOKEN, str(caught.exception))


# JSON escapes that leave half a surrogate pair alone, which is no text; and escapes that are text, with what each is.
HALF_PAIRS = (r"\ud800", r"\uDFFF", r"\udcb0\ud83d", r"\ud83d\u00e9", r"\\\ud83d")
WHOLE_TEXT = ((r"\ud83d\udcb0", "\U0001f4b0"), (r"\ufffd", "\ufffd"), (r"\\ud800", r"\ud800"))


def damaged_lines(line, amount, again):
    """(name, line) for each way line, a ledger line as the reader writes it, can be damaged and still read as the
    same record in Python: a field twice or in another case, a version that only equals the whole number, a time
    without its leading zeros. amount is its amount field as written, again another value of it.

    Go's decoder matches a name in any case and keeps the last of two, so its three ledger decoders refuse those
    (internal/event decodeFlexObject); its integer schema_version and its times, read only as _stamp writes them
    (parseFlexStamp), refuse the rest."""
    name, value = amount.split(":")
    version = re.search(r'"schema_version":(\d+)', line).group(0)
    other = '"' + name[1].upper() + name[2:]
    for what, old, new in (
            ("the amount twice", amount, "{},{}:{}".format(amount, name, again)),
            ("the amount twice alike", amount, "{0},{0}".format(amount)),
            ("the amount again in another case", amount, "{},{}:{}".format(amount, other, again)),
            ("the amount in another case alone", amount, "{}:{}".format(other, value)),
            ("the record's ID twice", '"id":', '"id":"ibkr-flex:1","id":'),
            ("the record's ID again in another case", '"id":', '"ID":"ibkr-flex:1","id":'),
            ("the payload twice", '"payload":', '"payload":{},"payload":'),
            ("its times without their leading zeros", "T05:00:00Z", "T5:0:0Z"),
            ("the version as a decimal", version, version + ".0"),
            ("the version with an exponent", version, version + "e0"),
            # true equals 1 alone: at version 2 it is refused with or without the type check.
            ("the version as true", version, '"schema_version":true')):
        # Both of a line's times are the same text, so they still agree with each other once damaged.
        assert line.count(old) == (2 if what.startswith("its times") else 1), (what, line)
        yield what, line.replace(old, new)


class ReadOnceHarness(unittest.TestCase):
    """A first run's durable log, the ledger's folder, and a reading of a fake Flex Web Service."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        # The ledger's folder is a child of a Flex state root of this test's own (HarnessIsolationTests).
        self.dir = Path(tmp.name) / "flex" / "boost"
        self.dir.mkdir(parents=True)
        self.ledger = self.dir / "cash-movements.jsonl"
        self.out = io.StringIO()
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 8530.0),
                                            ("s2", "2027-01-14T21:00:00Z", 11030.0)))

    def chain(self, approved_at, snapshots, approved=True, approval_version=3):
        """A first run approved at approved_at (its starting book stated), holding snapshots (ID, as of, value)."""
        self.log = self.dir / "run-{}.log".format(len(list(self.dir.glob("run-*.log"))) + 1)
        approval = run_approval(ACCOUNT, starting_book=({}, 8000.0))
        approval["approved_at"] = approved_at
        self.engine = LoggedEngine(str(self.log), approval=approval if approved else None,
                                   approval_version=approval_version)
        for ident, as_of, value in snapshots:
            snapshot(self.engine, ident, as_of, value)

    def statement(self, *rows, period=None):
        """statement.xml with its two transfers replaced by rows, each (ID, dateTime, amount[, currency][, type]), and
        its period (fromDate, toDate) replaced by period when given."""
        xml = fixture("statement.xml")
        if period is not None:
            xml = xml.replace(b'fromDate="20270112" toDate="20270115"',
                              'fromDate="{}" toDate="{}"'.format(*period).encode())
        start = xml.index(b'        <CashTransaction accountId="DU0000001" currency="USD" type="Deposits/Withdrawals" '
                          b'dateTime="20270114"')
        end = xml.index(b'        <CashTransaction accountId="DU0000001" currency="USD" type="Dividends"')
        lines = b"".join('        <CashTransaction accountId="DU0000001" currency="{}" type="{}" dateTime="{}" '
                         'amount="{}" transactionID="{}" levelOfDetail="DETAIL"/>\n'.format(
                             row[3] if len(row) > 3 else "USD", row[4] if len(row) > 4 else "Deposits/Withdrawals",
                             row[1], row[2], row[0]).encode() for row in rows)
        return xml[:start] + lines + xml[end:]

    def payloads(self):
        return {r["payload"]["transaction_id"]: r["payload"] for r in self.records()}

    def empty_statement(self, first, last):
        """A later window with no postings, after the refused row has dropped out."""
        xml = self.statement(period=(first, last))
        return re.sub(rb"<CashTransactions>.*?</CashTransactions>", b"<CashTransactions/>", xml, flags=re.DOTALL)

    def assert_set_aside(self, statement, *said):
        before = self.ledger.read_bytes() if self.ledger.exists() else None
        self.assertFalse(self.read(FakeFlex(statements=(statement,))))
        self.assertEqual(self.ledger.read_bytes() if self.ledger.exists() else None, before, "the ledger is untouched")
        status = self.status()
        self.assertEqual(status["state"], "set-aside")
        for text in said:
            self.assertIn(text, status["reason"])
        return status

    def read(self, service, now=datetime(2027, 1, 16, 2, 30, tzinfo=timezone.utc)):
        return flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger), get=service,
                              sleep=lambda s: None, now=lambda: now, err=self.out)

    def read_on(self, day, to_date):
        """A reading at 21:30 New York on day (a date), of a statement ending on to_date."""
        at = datetime(day.year, day.month, day.day, 21, 30, tzinfo=flex.NEW_YORK).astimezone(timezone.utc)
        return self.read(FakeFlex(statements=(self.statement(period=("20270112", to_date)),)), now=at)

    def records(self):
        return [json.loads(line) for line in self.ledger.read_text().splitlines()]

    def status(self):
        return json.loads(Path(str(self.ledger) + flex.STATUS_SUFFIX).read_text())

    def coverage(self, ledger=None):
        path = Path(str(ledger or self.ledger) + flex.COVERAGE_SUFFIX)
        return json.loads(path.read_text()) if path.exists() else None

    def fail_running_status(self, ledger):
        """Fail only this ledger's running status, leaving coverage and the final status writable."""
        write_whole = flex._write_whole

        def write(path, text, **kwargs):
            if path == str(ledger) + flex.STATUS_SUFFIX and json.loads(text)["state"] == "running":
                raise OSError(errno.EIO, "running status failed")
            return write_whole(path, text, **kwargs)

        return unittest.mock.patch.object(flex, "_write_whole", write)

    def engine_files(self):
        """The first run's own files, before any reading, so a subtest can start again from them (reset)."""
        return {p.name for p in self.dir.iterdir()}

    def reset(self, kept):
        for p in self.dir.iterdir():
            if p.name not in kept:
                p.unlink()


class AccountCapabilitiesTests(ReadOnceHarness):
    EARLIER = b'{"capability": "Cash", "checked_at": "2027-01-14T10:30:00Z", "state": "present"}\n'

    @property
    def observation(self):
        return Path(str(self.ledger) + ".account-capabilities.json")

    def activity(self, *sections):
        return fixture("statement.xml").replace(b"<CashTransactions>", "".join(sections).encode()
                                                 + b"<CashTransactions>")

    def information(self, value, account=ACCOUNT):
        return ('<AccountInformation accountId="{}" currency="USD" accountType="Individual" '
                'accountCapabilities="{}"/>').format(account, value)

    def assert_observed(self, xml, state, **fields):
        self.out = io.StringIO()
        self.assertTrue(self.read(FakeFlex(statements=(xml,))), self.out.getvalue())
        lines = self.out.getvalue().splitlines()
        expected = "flex: account capabilities: " + state
        if state == "present":
            expected += " ({})".format(fields["capability"])
        self.assertEqual([line for line in lines if "account capabilities" in line], [expected])
        self.assertNotEqual(lines[-1], expected)
        text = self.observation.read_text()
        for secret in (ACCOUNT, OTHER_ACCOUNT, TOKEN):
            self.assertNotIn(secret, text + self.out.getvalue())
        self.assertEqual(json.loads(text), dict(checked_at=self.status()["checked_at"], state=state, **fields))

    def test_only_exact_capabilities_in_the_instances_statement_are_present(self):
        other = '<FlexStatement accountId="{}">{}</FlexStatement>'.format(
            OTHER_ACCOUNT, self.information("Cash", OTHER_ACCOUNT))
        for value in ("Margin", "Cash", "Portfolio Margin"):
            with self.subTest(value=value):
                xml = self.activity(self.information(value)).replace(
                    b'<FlexStatements count="1">', b'<FlexStatements count="2">' + other.encode())
                self.assert_observed(xml, "present", capability=value)

    def test_unavailable_or_ambiguous_information_never_states_a_capability(self):
        margin = self.information("Margin")
        for state, xml in (
                ("absent", self.activity()),
                ("missing", self.activity('<AccountInformation accountType="Margin"/>')),
                ("repeated", self.activity(margin, margin)),
                ("other-account", self.activity(self.information("Cash", OTHER_ACCOUNT)))):
            with self.subTest(state=state):
                self.assert_observed(xml, state)

    def test_nested_or_non_leaf_information_is_ambiguous(self):
        margin = self.information("Margin")
        cash = self.information("Cash")
        for section in (margin[:-2] + ">" + cash + "</AccountInformation>",
                        margin[:-2] + "><Detail/></AccountInformation>",
                        margin + "<Group>" + cash + "</Group>"):
            with self.subTest(section=section):
                self.assert_observed(self.activity(section), "repeated")
        self.assert_observed(self.activity("<Group>", cash, "</Group>"), "present", capability="Cash")

    def test_unrecognised_values_leave_no_free_text_in_the_file_or_log(self):
        for value in ("margin", "Cash&#10;é", "", "type" + OTHER_ACCOUNT,
                      "x" * (64 - len(OTHER_ACCOUNT)) + OTHER_ACCOUNT + "suffix",
                      "{} {} {}".format(ACCOUNT, OTHER_ACCOUNT, TOKEN)):
            with self.subTest(value=value):
                self.assert_observed(self.activity(self.information(value)), "unrecognised")

    def test_a_refused_statement_leaves_the_previous_observation_alone(self):
        self.assert_observed(self.activity(self.information("Cash")), "present", capability="Cash")
        before = self.observation.read_bytes()
        self.out = io.StringIO()
        xml = self.activity(self.information("Margin")).replace(b"CashTransactions", b"NoCash")
        self.assert_set_aside(xml, "no Cash Transactions")
        self.assertEqual(self.observation.read_bytes(), before)
        self.assertNotIn("account capabilities", self.out.getvalue())

    def required_files(self, folder):
        return {p.name: p.read_bytes() for p in folder.iterdir() if p.name != self.observation.name}

    def full_read(self, folder, now=lambda: ExecutionsTests.MORNING, err=None, previous=None):
        folder.mkdir()
        if previous is not None:
            (folder / self.observation.name).write_bytes(previous)
        service = FakeFlex(statements=(self.activity(self.information("Margin")), "trade_confirms.xml"))
        out = err if err is not None else io.StringIO()
        result = flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(folder / self.ledger.name),
                                get=service, sleep=lambda s: None, now=now, err=out,
                                trades_query_id="654321", dividends=True)
        lines = out.getvalue().splitlines()
        self.assertNotIn(ACCOUNT, out.getvalue())
        self.assertTrue(lines[-1].startswith("flex: executions proof:"), lines)
        closing = [line for line in lines if "account capabilities" not in line]
        observed = [line for line in lines if "account capabilities" in line]
        return (result, self.required_files(folder), service.calls, closing), observed

    def baseline(self, **kwargs):
        with unittest.mock.patch.object(flex, "_observe_account_capabilities"):
            reading, lines = self.full_read(self.dir / "baseline", **kwargs)
        self.assertTrue(reading[0])
        self.assertEqual(lines, [])
        return reading

    def test_observation_under_lock_sees_final_files_and_cannot_delay_the_trades_period(self):
        before = datetime(2027, 1, 16, 4, 59, 59, tzinfo=timezone.utc)
        midnight = datetime(2027, 1, 16, 5, tzinfo=timezone.utc)
        clock = unittest.mock.Mock(return_value=before)
        baseline = self.baseline(now=clock)
        reads = clock.call_count
        clock.reset_mock()
        folder = self.dir / "observed"
        observe = flex._observe_account_capabilities
        snapshots = []

        def delayed(*args):
            with (folder / (self.ledger.name + flex.LOCK_SUFFIX)).open() as lock:
                with self.assertRaises(BlockingIOError):
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            snapshots.append(self.required_files(folder))
            clock.return_value = midnight
            observe(*args)

        with unittest.mock.patch.object(flex, "_observe_account_capabilities", delayed):
            reading, lines = self.full_read(folder, now=clock)
        self.assertEqual(lines, ["flex: account capabilities: present (Margin)"])
        self.assertEqual(snapshots, [baseline[1]])
        self.assertEqual(clock.call_count, reads)
        self.assertEqual(reading, baseline)

    def test_a_partial_write_leaves_no_temp_file_and_changes_no_other_byte_or_result(self):
        self.assert_disk_full(None)

    def test_disk_full_preserves_the_previous_observation(self):
        self.assert_disk_full(self.EARLIER)

    def assert_disk_full(self, previous):
        baseline = self.baseline()
        folder = self.dir / "failed"
        observation = folder / self.observation.name
        tmp = str(observation) + ".tmp"
        partial = []

        def disk_full(path, *args, **kwargs):
            stream = open(path, *args, **kwargs)
            if path in (tmp, str(observation)):
                write = stream.write

                def fail(text):
                    partial.append(write(text[:5]))
                    raise OSError(errno.ENOSPC, "disk full " + ACCOUNT)

                stream.write = fail
            return stream

        with unittest.mock.patch.object(flex, "open", disk_full, create=True):
            reading, lines = self.full_read(folder, previous=previous)
        self.assertEqual(partial, [5])
        if previous is None:
            self.assertFalse(os.path.lexists(observation))
        else:
            self.assertEqual(observation.read_bytes(), previous)
        self.assertFalse(os.path.lexists(tmp))
        self.assertEqual(reading, baseline)
        self.assertEqual(lines, ["flex: account capabilities: could not be recorded"])

    def test_failed_replace_preserves_the_previous_observation(self):
        baseline = self.baseline()
        folder = self.dir / "failed"
        observation = folder / self.observation.name
        tmp = str(observation) + ".tmp"
        replace = os.replace
        attempts = []

        def fail_replace(src, dst):
            if dst == str(observation):
                attempts.append(src)
                raise OSError(errno.EIO, "cannot replace " + ACCOUNT)
            replace(src, dst)

        with unittest.mock.patch.object(flex.os, "replace", fail_replace):
            reading, lines = self.full_read(folder, previous=self.EARLIER)
        self.assertEqual(observation.read_bytes(), self.EARLIER)
        self.assertEqual(attempts, [tmp])
        self.assertFalse(os.path.lexists(tmp))
        self.assertEqual(reading, baseline)
        self.assertEqual(lines, ["flex: account capabilities: could not be recorded"])

    def test_the_next_observation_clears_a_stale_temp_file(self):
        tmp = Path(str(self.observation) + ".tmp")
        tmp.write_bytes(b'{"partial"')
        self.assert_observed(self.activity(self.information("Cash")), "present", capability="Cash")
        self.assertFalse(tmp.exists())

    def test_the_observation_has_the_same_permissions_as_the_cash_status(self):
        self.assert_observed(self.activity(self.information("Cash")), "present", capability="Cash")
        status = Path(str(self.ledger) + flex.STATUS_SUFFIX)
        self.assertEqual(self.observation.stat().st_mode, status.stat().st_mode)

    def test_a_link_at_the_temp_name_is_removed_without_writing_to_its_target(self):
        tmp = Path(str(self.observation) + ".tmp")
        for link in (os.symlink, os.link):
            with self.subTest(link=link.__name__):
                target = self.dir / link.__name__
                target.write_bytes(b"unchanged")
                link(target, tmp)
                try:
                    self.assert_observed(self.activity(self.information("Cash")), "present", capability="Cash")
                    self.assertEqual(target.read_bytes(), b"unchanged")
                    self.assertFalse(os.path.lexists(tmp))
                finally:
                    tmp.unlink(missing_ok=True)

    def test_a_link_planted_after_unlink_cannot_redirect_the_observation(self):
        self.assert_planted_link_refused(os.symlink, ([errno.EEXIST], [errno.ELOOP]))

    def test_a_hard_link_planted_after_unlink_cannot_redirect_the_observation(self):
        # Only exclusive creation refuses a hard link; no-follow alone opens it.
        self.assert_planted_link_refused(os.link, ([errno.EEXIST],))

    def assert_planted_link_refused(self, plant, allowed):
        self.assert_observed(self.activity(self.information("Cash")), "present", capability="Cash")
        before = self.observation.read_bytes()
        tmp = Path(str(self.observation) + ".tmp")
        tmp.write_bytes(b"stale")
        target = self.dir / "target"
        target.write_bytes(b"unchanged")
        errors = []

        def plant_before_open(path, *args, **kwargs):
            if path != str(tmp):
                return open(path, *args, **kwargs)
            plant(target, tmp)
            try:
                return open(path, *args, **kwargs)
            except OSError as exc:
                errors.append(exc.errno)
                raise

        self.out = io.StringIO()
        service = FakeFlex(statements=(self.activity(self.information("Margin")),))
        with unittest.mock.patch.object(flex, "open", plant_before_open, create=True):
            self.assertTrue(self.read(service), self.out.getvalue())
        self.assertEqual(target.read_bytes(), b"unchanged")
        self.assertEqual(self.observation.read_bytes(), before)
        self.assertFalse(os.path.lexists(tmp))
        self.assertIn(errors, allowed)
        lines = [line for line in self.out.getvalue().splitlines() if "account capabilities" in line]
        self.assertEqual(lines, ["flex: account capabilities: could not be recorded"])

    def test_directory_sync_failure_reports_unconfirmed_recording_after_replacement(self):
        baseline = self.baseline()
        folder = self.dir / "unsynced"
        observation = folder / self.observation.name
        sync = flex._sync_directory
        failed = False

        def fail_after_replace(directory):
            nonlocal failed
            if observation.exists() and not failed:
                failed = True
                raise OSError("cannot sync " + ACCOUNT)
            sync(directory)

        with unittest.mock.patch.object(flex, "_sync_directory", fail_after_replace):
            reading, lines = self.full_read(folder)
        self.assertEqual(json.loads(observation.read_text())["capability"], "Margin")
        self.assertEqual(lines, ["flex: account capabilities: could not be recorded"])
        self.assertEqual(reading, baseline)

    def test_a_parser_exception_is_confined_to_the_observation(self):
        baseline = self.baseline()
        with unittest.mock.patch.object(flex, "_account_capabilities", side_effect=RuntimeError(ACCOUNT)):
            reading, lines = self.full_read(self.dir / "failed")
        self.assertEqual(lines, ["flex: account capabilities: could not be recorded"])
        self.assertEqual(reading, baseline)

    def test_a_stream_rejecting_the_observation_cannot_change_the_reading(self):
        class DiagnosticFailure(BaseException):
            pass

        class RejectObservation(io.StringIO):
            def write(self, text):
                if rejected in text:
                    raise error("diagnostic rejected")
                return super().write(text)

        baseline = self.baseline()
        failure = ["flex: account capabilities: could not be recorded"]
        for name, rejected, error, expected in (
                ("success", "account capabilities: present", ValueError, failure),
                ("both", "account capabilities", ValueError, [])):
            with self.subTest(name=name):
                reading, lines = self.full_read(self.dir / name, err=RejectObservation())
                self.assertEqual(lines, expected)
                self.assertEqual(reading, baseline)
        # A stop (a BaseException that is not an Exception) is never swallowed by the observation.
        rejected, error = "account capabilities", DiagnosticFailure
        with self.assertRaises(DiagnosticFailure):
            self.full_read(self.dir / "stop", err=RejectObservation())

    def assert_crash_skips_observation(self, failure, error, closing_pattern):
        for before in (None, self.EARLIER):
            with self.subTest(previous=before is not None):
                if before is not None:
                    self.observation.write_bytes(before)
                out = io.StringIO()
                service = FakeFlex(statements=(self.activity(self.information("Margin")), "trade_confirms.xml"))
                with failure, self.assertRaises(error):
                    flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger), get=service,
                                   sleep=lambda s: None, now=lambda: ExecutionsTests.MORNING, err=out,
                                   trades_query_id="654321")
                if before is None:
                    self.assertFalse(self.observation.exists())
                else:
                    self.assertEqual(self.observation.read_bytes(), before)
                self.assertNotIn("account capabilities", out.getvalue())
                self.assertRegex(out.getvalue().splitlines()[-1], closing_pattern)

    def test_held_closing_lines_are_printed_when_the_token_release_raises(self):
        release = flex._TokenLock.release

        def release_fails(lock):
            release(lock)
            raise OSError("release failed")

        failure = unittest.mock.patch.object(flex._TokenLock, "release", release_fails)
        self.assert_crash_skips_observation(failure, OSError, r"^flex: executions proof:")

    def test_held_closing_lines_are_printed_when_the_proof_step_raises(self):
        def proof_then_crash(status, *args):
            args[6]("flex: executions proof: held line")
            raise RuntimeError("proof step crashed")

        failure = unittest.mock.patch.object(flex, "_read_executions_once", proof_then_crash)
        self.assert_crash_skips_observation(failure, RuntimeError, r"^flex: executions proof: held line$")


class LedgerNumberTests(unittest.TestCase):
    # Use the same lines the writer tests check byte for byte. Change only
    # the stated number, before any JSON parser can round it (ADR 0019).
    AT_LIMIT = "100." + "0" * 60

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name) / "ledger.jsonl"

    def fields(self):
        cash = fixture("cash-movements.jsonl").decode().splitlines()
        costs = fixture("costs.jsonl").decode().splitlines()
        dividends = fixture("dividends.jsonl").decode().splitlines()
        yield flex.read_ledger, "amount", cash[0]
        yield flex.read_ledger, "equity_before", cash[0]
        yield flex.read_costs, "amount", costs[0]
        yield flex.read_dividends, "cash_amount", dividends[0]
        yield flex.read_costs, "amount", costs[1] + "\n" + costs[4]
        yield flex.read_dividends, "cash_amount", dividends[0] + "\n" + dividends[2]

    def with_token(self, lines, field, token):
        prefix, separator, line = lines.rpartition("\n")
        original = json.loads(line)["payload"][field]
        changed = line.replace('"{}":{}'.format(field, original), '"{}":{}'.format(field, token))
        self.path.write_text(prefix + separator + changed + "\n")

    def test_inexact_or_overlong_numbers_refuse_the_whole_ledger(self):
        for reader, field, lines in self.fields():
            for token in ("0.10000000000000001", "12345678901234567890", "1000000000000000128",
                          self.AT_LIMIT + "0", "1" + "0" * 64, "1e-400", "1e1000001", "1e-1000001"):
                line = lines.count("\n") + 1
                with self.subTest(reader=reader.__name__, field=field, line=line, token=token):
                    self.with_token(lines, field, token)
                    with self.assertRaisesRegex(flex.StatementRefused, "line {}".format(line)):
                        reader(self.path)

    def test_a_zero_with_an_exponent_beyond_400_refuses_the_whole_ledger(self):
        # The engine bounds the written exponent before reading the value, zero or not
        # (internal/event maxJSONDecimalExponent).
        for reader, field, lines in self.fields():
            for token in ("0e-401", "0E+401", "-0e401", "0.0e-0401"):
                line = lines.count("\n") + 1
                with self.subTest(reader=reader.__name__, field=field, line=line, token=token):
                    self.with_token(lines, field, token)
                    with self.assertRaisesRegex(flex.StatementRefused, "line {}".format(line)):
                        reader(self.path)
            if lines.count("\n"):
                # A restatement to zero is stated; at the bound the engine reads it.
                for token in ("0e-400", "0E+400"):
                    with self.subTest(reader=reader.__name__, field=field, token=token):
                        self.with_token(lines, field, token)
                        (record,) = reader(self.path).values()
                        self.assertEqual(record["payload"][field], 0)

    def test_exact_numbers_in_other_notations_are_accepted(self):
        for reader, field, lines in self.fields():
            for token in ("100", "1e2", self.AT_LIMIT, "12345678901234567000", "5e-324"):
                with self.subTest(reader=reader.__name__, field=field, token=token):
                    self.with_token(lines, field, token)
                    (record,) = reader(self.path).values()
                    self.assertIs(type(record["schema_version"]), int)
                    self.assertEqual(Decimal(str(record["payload"][field])), Decimal(token))


class ReadOnceTests(ReadOnceHarness):
    def test_each_transfer_is_one_cash_movement_with_the_equity_before_it(self):
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.records(), [
            {"id": "ibkr-flex:900000101", "type": "account.cash-movement", "schema_version": 2,
             "event_time": "2027-01-14T05:00:00Z", "source": "ibkr-flex",
             "payload": {"as_of": "2027-01-14T05:00:00Z", "amount": 2500.0, "equity_before": 8530.0,
                         "currency": "USD", "transaction_id": "900000101"}},
            {"id": "ibkr-flex:900000102", "type": "account.cash-movement", "schema_version": 2,
             "event_time": "2027-01-15T15:15:00Z", "source": "ibkr-flex",
             "payload": {"as_of": "2027-01-15T15:15:00Z", "amount": -400.5, "equity_before": 11030.0,
                         "currency": "USD", "transaction_id": "900000102"}},
        ], "dividends and interest are costs-ledger business, not cash movements")
        status = self.status()
        self.assertEqual((status["state"], status["written"], status["checked_at"]),
                         ("read", 2, "2027-01-16T02:30:00Z"))

    def test_the_payload_is_the_one_the_engine_decodes(self):
        # internal/event's TestTheIBKRAdapterPayloadsDecodeAndValidate reads this file at version 2.
        self.read(FakeFlex())
        self.assertEqual(self.records()[0]["payload"], json.loads((TESTDATA / "cash_movement.json").read_text()))

    def test_an_approximated_payload_is_one_the_engine_decodes(self):
        # internal/event's TestTheIBKRAdapterPayloadsDecodeAndValidate reads this file at version 2 too.
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9030.0),))
        self.read(FakeFlex(statements=(self.statement(("900000201", "20270114;140000", "2500")),)))
        self.assertEqual(self.records()[0]["payload"],
                         json.loads((TESTDATA / "cash_movement_approximated.json").read_text()))

    def test_the_status_file_is_the_one_the_engine_reads(self):
        # cmd/engine's TestTheEngineReadsTheStatusFileTheFlexReaderWrites reads this file (ADR 0015).
        self.read(FakeFlex())
        self.assertEqual(Path(str(self.ledger) + flex.STATUS_SUFFIX).read_bytes(), fixture("status.json"))

    def test_a_second_run_writes_nothing_already_in_the_ledger(self):
        self.read(FakeFlex())
        first = self.ledger.read_bytes()
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.ledger.read_bytes(), first)
        self.assertEqual(self.status()["written"], 0)

    def test_a_later_statement_adds_only_the_new_transfer(self):
        self.read(FakeFlex())
        later = fixture("statement.xml").replace(
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Dividends"',
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Deposits/Withdrawals" '
            b'dateTime="20270115;120000" amount="100" transactionID="900000110" levelOfDetail="DETAIL"/>\n'
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Dividends"')
        self.read(FakeFlex(statements=(later,)))
        self.assertEqual([r["id"] for r in self.records()],
                         ["ibkr-flex:900000101", "ibkr-flex:900000102", "ibkr-flex:900000110"])

    def test_a_known_transfer_restated_differently_sets_the_reader_aside(self):
        self.read(FakeFlex())
        before = self.ledger.read_bytes()
        changed = fixture("statement.xml").replace(b'amount="2500" transactionID', b'amount="2600" transactionID')
        self.assertFalse(self.read(FakeFlex(statements=(changed,))))
        self.assertEqual(self.ledger.read_bytes(), before)
        self.assertEqual(self.status()["state"], "set-aside")
        self.assertIn("900000101", self.status()["reason"])

    def test_a_transfer_before_the_approval_is_in_the_first_book(self):
        # The first book is the starting book the owner states at the first run's approval: its time is the cutoff.
        # The deposit is dated by day alone, the day before the approval's.
        self.chain("2027-01-15T14:00:00Z", (("s1", "2027-01-15T21:00:00Z", 11030.0),))
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual([r["id"] for r in self.records()], ["ibkr-flex:900000102"])
        self.assertIn("900000101", self.out.getvalue())
        self.assertEqual(self.status()["in_first_book"], 1)

    def test_a_first_run_approved_at_each_version_stating_the_book_has_its_time_read(self):
        # Versions 3 to 8 of operator.run.approved state the starting book;
        # cmd/engine records the current one (internal/event).
        for version in (3, 4, 5, 6, 7, 8):
            with self.subTest(version=version):
                self.chain("2027-01-15T14:00:00Z", (("s1", "2027-01-15T21:00:00Z", 11030.0),),
                           approval_version=version)
                self.assertTrue(self.read(FakeFlex()))
                self.assertEqual(self.status()["in_first_book"], 1)

    def test_a_transfer_on_the_first_snapshots_day_after_the_approval_is_written(self):
        # Approved 08:00 New York, a deposit at 14:00, the first close snapshot at 16:00, which already holds it.
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9030.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000201", "20270114;140000", "2500")),))))
        self.assertEqual(self.payloads()["900000201"], {
            "as_of": "2027-01-14T19:00:00Z", "amount": 2500.0, "equity_before": 6530.0, "currency": "USD",
            "transaction_id": "900000201", "equity_before_basis": "next-snapshot-less-amount"})
        self.assertEqual(self.status()["in_first_book"], 0)

    def test_a_date_only_transfer_on_the_approval_day_is_written(self):
        # The owner's book was read before the approval, so a transfer IBKR dates by that day alone cannot be in it:
        # it is taken as after the approval, its equity before from the first snapshot after it.
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9030.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000202", "20270114", "2500")),))))
        self.assertEqual(self.payloads()["900000202"], {
            "as_of": "2027-01-14T05:00:00Z", "amount": 2500.0, "equity_before": 6530.0, "currency": "USD",
            "transaction_id": "900000202", "equity_before_basis": "next-snapshot-less-amount"})
        status = self.status()
        self.assertEqual((status["in_first_book"], status["date_only_on_approval_day"]), (0, 1))

    def test_a_date_only_transfer_on_the_day_before_the_approval_is_in_the_first_book(self):
        self.chain("2027-01-15T13:00:00Z", (("s1", "2027-01-15T21:00:00Z", 9030.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000214", "20270114", "2500")),))))
        self.assertFalse(self.ledger.exists())
        status = self.status()
        self.assertEqual((status["in_first_book"], status["date_only_on_approval_day"]), (1, 0))

    def evening_approval(self):
        """A first run approved at 17:00 New York on the 14th, after that session's close, and a deposit IBKR dates
        by the 14th alone: the starting book may or may not hold it."""
        self.chain("2027-01-14T22:00:00Z", (("s1", "2027-01-15T21:00:00Z", 9030.0),))
        return self.statement(("900000230", "20270114", "2500"), period=("20270114", "20270115"))

    def test_a_date_only_transfer_on_an_evening_approvals_day_is_set_aside_as_ambiguous(self):
        self.assertFalse(self.read(FakeFlex(statements=(self.evening_approval(),))))
        status = self.status()
        self.assertEqual(status["state"], "ambiguous-transfer")
        for text in ("900000230", "2500", "--resolve 900000230=in-first-book", "--resolve 900000230=after-approval"):
            self.assertIn(text, status["reason"])
        self.assertNotIn(ACCOUNT, json.dumps(status) + self.out.getvalue())
        self.assertFalse(self.ledger.exists())
        self.assertFalse(Path(str(self.ledger) + flex.COVERAGE_SUFFIX).exists())

    def set_aside_as_ambiguous(self):
        """The evening approval's statement, read once and set aside as ambiguous: the state a decision answers."""
        statement = self.evening_approval()
        self.assertFalse(self.read(FakeFlex(statements=(statement,))))
        self.assertEqual(self.status()["ambiguous"], ["900000230"])
        return statement

    def test_an_ambiguous_transfer_resolved_after_the_approval_is_written(self):
        statement = self.set_aside_as_ambiguous()
        flex.record_resolutions(str(self.ledger), {"900000230": flex.AFTER_APPROVAL})
        self.assertTrue(self.read(FakeFlex(statements=(statement,))))
        self.assertEqual(self.payloads()["900000230"], {
            "as_of": "2027-01-14T05:00:00Z", "amount": 2500.0, "equity_before": 6530.0, "currency": "USD",
            "transaction_id": "900000230", "equity_before_basis": "next-snapshot-less-amount"})
        status = self.status()
        self.assertEqual((status["resolved"], status["in_first_book"]), (1, 0))
        self.assertTrue(self.read(FakeFlex(statements=(statement,))), "the decision is kept for later readings")

    def test_an_ambiguous_transfer_resolved_in_the_first_book_is_not_written(self):
        statement = self.set_aside_as_ambiguous()
        flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        self.assertTrue(self.read(FakeFlex(statements=(statement,))))
        self.assertFalse(self.ledger.exists())
        status = self.status()
        self.assertEqual((status["resolved"], status["in_first_book"]), (1, 1))
        self.assertIn("900000230", self.out.getvalue())
        self.assertTrue(self.read(FakeFlex(statements=(statement,))), "the decision is kept for later readings")
        self.assertFalse(self.ledger.exists())

    def test_a_resolution_is_never_changed(self):
        self.set_aside_as_ambiguous()
        flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.record_resolutions(str(self.ledger), {"900000230": flex.AFTER_APPROVAL})
        self.assertIn("900000230", str(caught.exception))
        self.assertEqual(flex.read_resolutions(str(self.ledger) + flex.RESOLUTIONS_SUFFIX),
                         {"900000230": flex.IN_FIRST_BOOK})

    def test_an_identical_decision_is_recorded_again_once_the_reader_is_no_longer_waiting(self):
        # After a good reading the status no longer lists the transfer as ambiguous; repeating the same decision is
        # allowed (it changes nothing), while a different one is refused, naming the decision on record.
        statement = self.set_aside_as_ambiguous()
        flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        self.assertTrue(self.read(FakeFlex(statements=(statement,))))
        self.assertNotIn("ambiguous", self.status())
        flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.record_resolutions(str(self.ledger), {"900000230": flex.AFTER_APPROVAL})
        self.assertEqual(str(caught.exception), "transfer 900000230 is already recorded as in-first-book; a recorded "
                                                "decision is never changed (docs/manual/reconciliation.md)")
        self.assertEqual(flex.read_resolutions(str(self.ledger) + flex.RESOLUTIONS_SUFFIX),
                         {"900000230": flex.IN_FIRST_BOOK})

    def test_a_decision_for_a_transfer_already_in_the_ledger_is_refused(self):
        self.assertTrue(self.read(FakeFlex()))
        self.assertIn("900000101", self.payloads())
        Path(str(self.ledger) + flex.STATUS_SUFFIX).write_text(json.dumps(
            {"state": "ambiguous-transfer", "ambiguous": ["900000101"]}))
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.record_resolutions(str(self.ledger), {"900000101": flex.IN_FIRST_BOOK})
        self.assertIn("already journalled as ibkr-flex:900000101", str(caught.exception))
        self.assertFalse(Path(str(self.ledger) + flex.RESOLUTIONS_SUFFIX).exists())

    def test_a_decision_is_refused_unless_the_last_reading_set_that_transfer_aside_as_ambiguous(self):
        self.set_aside_as_ambiguous()
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.record_resolutions(str(self.ledger), {"900000999": flex.IN_FIRST_BOOK})
        self.assertIn("waiting on", str(caught.exception))
        self.assertIn("900000230", str(caught.exception))
        Path(str(self.ledger) + flex.STATUS_SUFFIX).write_text(json.dumps({"state": "read"}))
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        self.assertIn("not waiting on a decision", str(caught.exception))
        Path(str(self.ledger) + flex.STATUS_SUFFIX).unlink()
        with self.assertRaises(flex.StatementRefused):
            flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        self.assertFalse(Path(str(self.ledger) + flex.RESOLUTIONS_SUFFIX).exists())

    def test_a_decision_waits_a_short_while_for_a_reading_then_says_so(self):
        self.set_aside_as_ambiguous()
        waits = []
        with open(str(self.ledger) + flex.LOCK_SUFFIX, "a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            with self.assertRaises(flex.StatementRefused) as caught:
                flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK}, wait=3,
                                        sleep=waits.append)
        self.assertIn("a reading is running, try again in a few minutes", str(caught.exception))
        self.assertTrue(waits and sum(waits) >= 3)
        self.assertFalse(Path(str(self.ledger) + flex.RESOLUTIONS_SUFFIX).exists())

    def test_a_recorded_decision_the_statement_now_contradicts_sets_the_reader_aside(self):
        # Recorded while the transfer was dated by day alone; IBKR later gives it a time after the approval.
        self.set_aside_as_ambiguous()
        flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        restated = self.statement(("900000230", "20270114;180000", "2500"), period=("20270114", "20270115"))
        self.assertFalse(self.read(FakeFlex(statements=(restated,))))
        status = self.status()
        self.assertEqual(status["state"], "set-aside")
        self.assertIn("900000230", status["reason"])
        self.assertIn("in-first-book", status["reason"])
        self.assertFalse(self.ledger.exists())

    def test_a_resolutions_file_not_as_the_reader_writes_it_sets_the_reader_aside(self):
        Path(str(self.ledger) + flex.RESOLUTIONS_SUFFIX).write_text('{"900000230": "maybe"}\n')
        self.assert_set_aside(fixture("statement.xml"), "resolutions")

    def test_a_resolutions_file_not_utf8_is_refused_by_name_and_nothing_is_written(self):
        statement = self.set_aside_as_ambiguous()
        resolutions = Path(str(self.ledger) + flex.RESOLUTIONS_SUFFIX)
        flex.record_resolutions(str(self.ledger), {"900000230": flex.IN_FIRST_BOOK})
        good = resolutions.read_bytes()
        refusal = "the resolutions file {} is not UTF-8 text".format(resolutions)
        for name, raw in (("no text at all", b"\xff\xfe\n"), ("a byte in an ID", good.replace(b"900000230", b"9000\xff0230")),
                          ("half a character", good + b"\xc3")):
            with self.subTest(name):
                resolutions.write_bytes(raw)
                with self.assertRaises(flex.StatementRefused) as refused:
                    flex.read_resolutions(str(resolutions))
                self.assertIn(refusal, str(refused.exception))
                self.assertFalse(self.read(FakeFlex(statements=(statement,))))
                self.assertEqual(self.status()["state"], "set-aside")
                self.assertIn(refusal, self.status()["reason"])
                self.assertFalse(self.ledger.exists())
                self.assertFalse(Path(str(self.ledger) + flex.COVERAGE_SUFFIX).exists())
                self.assertEqual(resolutions.read_bytes(), raw, "the file is left as it was")
        resolutions.write_bytes(good)
        self.assertTrue(self.read(FakeFlex(statements=(statement,))), "put back, the decision is honoured")
        self.assertEqual(self.status()["resolved"], 1)

    def test_two_transfers_before_the_first_snapshot_each_take_it_less_those_up_to_it(self):
        # Approved 08:00 New York; +2500 at 10:00 and -300 at 14:00; the first close snapshot, 9030, holds both.
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9030.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000215", "20270114;100000", "2500"), ("900000216", "20270114;140000", "-300")),))))
        self.assertEqual({k: (v["equity_before"], v.get("equity_before_basis")) for k, v in self.payloads().items()},
                         {"900000215": (6830.0, "next-snapshot-less-amount"),
                          "900000216": (9330.0, "next-snapshot-less-amount")})

    def test_two_transfers_after_the_close_each_take_that_days_snapshot_less_those_from_it_on(self):
        # The close snapshot, 9600, is read after both: +500 at 16:30 and -200 at 18:00.
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9600.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000217", "20270114;163000", "500"), ("900000218", "20270114;180000", "-200")),))))
        self.assertEqual({k: (v["equity_before"], v.get("equity_before_basis")) for k, v in self.payloads().items()},
                         {"900000217": (9300.0, "same-day-snapshot-less-amount"),
                          "900000218": (9800.0, "same-day-snapshot-less-amount")})

    def test_the_first_runs_approval_is_the_cutoff_in_a_chain_of_two_runs(self):
        # The first run approved on the 13th holds the snapshots; a fresh run approved on the 15th restates a book.
        # A transfer on the 14th is after the first run's approval, so it is written, never taken as in either book.
        self.chain("2027-01-13T13:00:00Z", (("s1", "2027-01-13T21:00:00Z", 8530.0),
                                            ("s2", "2027-01-14T21:00:00Z", 11030.0)))
        fresh = run_approval(ACCOUNT, previous_log=self.log.name, previous_log_final_hash=final_hash(str(self.log)),
                             starting_book=({}, 8000.0))
        fresh["approved_at"] = "2027-01-15T13:00:00Z"
        self.log = self.dir / "run-fresh.log"
        LoggedEngine(str(self.log), approval=fresh)
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000219", "20270114;100000", "100")),))))
        self.assertEqual(self.payloads()["900000219"]["equity_before"], 8530.0)
        self.assertEqual(self.status()["in_first_book"], 0)

    def test_an_approval_with_no_new_york_day_is_refused_not_raised(self):
        # Every step compares with the New York day of the approval, so one
        # that has none is refused where the chain is read (fail closed, AGENTS.md).
        self.chain("0001-01-01T01:00:00Z", (("s1", "2027-01-13T21:00:00Z", 8530.0),))
        self.assertFalse(self.read(FakeFlex(statements=(self.statement(("900000219", "20270114;100000", "100")),))))
        self.assertIn("no New York day", self.status()["reason"])

    def test_a_transfer_after_an_early_close_takes_that_days_snapshot_less_itself(self):
        # 26 November 2027 closes at 1 p.m. New York (adapter/marketdata/nyse_calendar.py): the close snapshot is
        # stamped 13:00 and read after it, so it holds a deposit at 14:00.
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-11-24T21:00:00Z", 4900.0),
                                            ("s2", "2027-11-26T18:00:00Z", 6000.0)))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000220", "20271126;140000", "1000"),
                                                                      period=("20270112", "20271126")),))))
        self.assertEqual((self.payloads()["900000220"]["equity_before"],
                          self.payloads()["900000220"].get("equity_before_basis")),
                         (5000.0, "same-day-snapshot-less-amount"))

    def test_a_close_is_the_sessions_official_close(self):
        for moment, close in ((datetime(2027, 1, 14, 21, 0, tzinfo=timezone.utc), True),
                              (datetime(2027, 11, 26, 18, 0, tzinfo=timezone.utc), True),
                              (datetime(2027, 11, 26, 21, 0, tzinfo=timezone.utc), False),
                              (datetime(2027, 1, 16, 21, 0, tzinfo=timezone.utc), False),
                              (datetime(2027, 1, 14, 21, 0, 1, tzinfo=timezone.utc), False)):
            with self.subTest(moment=moment):
                self.assertEqual(flex._is_close_stamp(moment), close)

    def test_a_snapshot_outside_the_nyse_calendar_is_refused(self):
        moment = datetime(flex.nyse_calendar.LAST_YEAR + 1, 1, 2, 21, 0, tzinfo=timezone.utc)
        with self.assertRaises(flex.StatementRefused) as caught:
            flex._is_close_stamp(moment)
        self.assertIn("NYSE calendar", str(caught.exception))

    def test_a_transfer_after_a_snapshot_outside_the_nyse_calendar_sets_the_reader_aside(self):
        year = flex.nyse_calendar.LAST_YEAR + 1
        self.chain("2027-01-12T14:00:00Z", (("s1", "{}-01-02T21:00:00Z".format(year), 9000.0),))
        status = self.assert_set_aside(self.statement(("900000227", "{}0103;100000".format(year), "100"),
                                                      period=("20270112", "{}0103".format(year))),
                                       "NYSE calendar", "{}-01-02T21:00:00Z".format(year))
        self.assertIsNone(status["code"])

    def test_a_transfer_after_the_approval_with_no_snapshot_yet_sets_the_reader_aside(self):
        self.chain("2027-01-14T13:00:00Z", ())
        self.assert_set_aside(self.statement(("900000203", "20270114;140000", "2500")), "900000203",
                              "first close snapshot")

    def test_a_chain_with_no_first_run_approval_sets_the_reader_aside(self):
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9030.0),), approved=False)
        self.assert_set_aside(fixture("statement.xml"), "starting book")

    def test_only_the_first_runs_approval_is_the_first_books_time(self):
        # A fresh run's approval may restate a book; a chain whose first run has no approval has no first book.
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-13T21:00:00Z", 8530.0),), approved=False)
        fresh = run_approval(ACCOUNT, previous_log=self.log.name, previous_log_final_hash=final_hash(str(self.log)),
                             starting_book=({}, 8000.0))
        self.log = self.dir / "run-fresh.log"
        LoggedEngine(str(self.log), approval=fresh)
        self.assert_set_aside(fixture("statement.xml"), "starting book")

    def test_a_snapshot_the_reader_does_not_know_sets_it_aside(self):
        # Versions 3 (Boost) and 4 (an IRA) are read; any other is refused, never read as absent.
        commit(self.engine, "s9", kind="account.snapshot", version=5, payload={"as_of": "2027-01-15T21:00:00Z"})
        self.assert_set_aside(fixture("statement.xml"), "version 5")

    def test_a_late_added_earlier_transfer_is_written_and_says_a_later_one_was_written_first(self):
        # Evening of the 14th: X at 10:00, +1000, written from the 13th's close (8000). Evening of the 15th IBKR also
        # shows W at 09:00 the same day, +500: W is written from the same close, and says X was written first, whose
        # equity_before (8000, without W) is not revised.
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 8000.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000221", "20270114;100000", "1000")),))))
        first = self.ledger.read_text()
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000222", "20270114;090000", "500"), ("900000221", "20270114;100000", "1000")),))))
        self.assertTrue(self.ledger.read_text().startswith(first), "the record written first is not changed")
        records = {r["payload"]["transaction_id"]: r for r in self.records()}
        self.assertEqual(records["900000222"]["payload"]["equity_before"], 8000.0)
        self.assertEqual(records["900000222"]["note"], flex.LATER_WRITTEN_FIRST)
        self.assertNotIn("note", records["900000221"])
        self.assertEqual(self.status()["out_of_order"], 1)
        self.assertIn("900000222", self.out.getvalue())

    def test_a_late_added_later_evening_transfer_says_an_earlier_one_was_written_first(self):
        # After the close the earlier transfer's figure takes the later ones off the snapshot, so one added later in
        # the same evening leaves the earlier record's figure without it: that is said on the new record too.
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000223", "20270114;163000", "100")),))))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000223", "20270114;163000", "100"), ("900000224", "20270114;180000", "200")),))))
        records = {r["payload"]["transaction_id"]: r for r in self.records()}
        self.assertEqual(records["900000224"]["payload"]["equity_before"], 10830.0)
        self.assertEqual(records["900000224"]["note"], flex.EARLIER_WRITTEN_FIRST)
        self.assertEqual(self.status()["out_of_order"], 1)

    def test_a_late_added_evening_transfer_says_an_earlier_one_from_before_the_first_snapshot_was_written_first(self):
        # Approved 08:00 New York on the 14th; +1000 at 10:00 is written from that day's close snapshot less the
        # transfers up to its reading. A +200 at 18:00 IBKR adds a reading late is in that figure too (the snapshot,
        # read later, holds it), so the new record says the earlier one was written first.
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9200.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000228", "20270114;100000", "1000")),))))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000228", "20270114;100000", "1000"), ("900000229", "20270114;180000", "200")),))))
        records = {r["payload"]["transaction_id"]: r for r in self.records()}
        self.assertEqual(records["900000228"]["payload"]["equity_before"], 8200.0)
        self.assertEqual(records["900000229"]["payload"]["equity_before"], 9000.0)
        self.assertEqual(records["900000229"]["note"], flex.EARLIER_WRITTEN_FIRST)
        self.assertEqual(self.status()["out_of_order"], 1)

    def test_a_late_added_transfer_before_the_first_snapshot_after_an_evening_one_carries_no_note(self):
        # The evening transfer's figure takes only that evening's transfers off the snapshot, so a morning one added
        # later is in no figure already written.
        self.chain("2027-01-14T13:00:00Z", (("s1", "2027-01-14T21:00:00Z", 9200.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000229", "20270114;180000", "200")),))))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000228", "20270114;100000", "1000"), ("900000229", "20270114;180000", "200")),))))
        self.assertNotIn("note", {r["payload"]["transaction_id"]: r for r in self.records()}["900000228"])
        self.assertEqual(self.status()["out_of_order"], 0)

    def test_a_ledger_note_not_one_the_reader_writes_sets_the_reader_aside(self):
        self.read(FakeFlex())
        good = self.ledger.read_text().splitlines()
        record = json.loads(good[1])
        record["note"] = "anything"
        self.ledger.write_text(good[0] + "\n" + json.dumps(record) + "\n")
        self.assert_set_aside(fixture("statement.xml"), "line 2")

    def test_transfers_in_one_reading_in_time_order_carry_no_note(self):
        self.read(FakeFlex())
        self.assertEqual([("note" in r) for r in self.records()], [False, False])
        self.assertEqual(self.status()["out_of_order"], 0)

    def test_each_reading_keeps_the_period_it_covered_less_its_last_day(self):
        # The statement's last day is not complete when it is read: a transfer that day can reach IBKR's report
        # after the evening's reading, so it is covered only up to the day before.
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.coverage(), {"from_date": "20270112", "covered_to": "20270114"})
        self.assertEqual(self.status()["covered_to"], "20270114")

    def test_a_statement_starting_on_the_last_readings_last_day_is_read(self):
        self.assertTrue(self.read(FakeFlex()))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(period=("20270115", "20270118")),))))
        self.assertEqual(self.coverage(), {"from_date": "20270115", "covered_to": "20270117"})

    def test_a_statement_starting_the_day_after_the_last_readings_last_day_is_a_coverage_gap(self):
        # The last reading ended on the 15th, read that evening: a transfer IBKR posts for the 15th afterwards is in
        # no statement that starts on the 16th.
        self.assertTrue(self.read(FakeFlex()))
        self.assertFalse(self.read(FakeFlex(statements=(self.statement(period=("20270116", "20270118")),))))
        self.assertEqual(self.status()["state"], "coverage-gap")
        self.assertIn("20270115", self.status()["reason"])
        self.assertEqual(self.coverage(), {"from_date": "20270112", "covered_to": "20270114"}, "coverage not moved on")

    def test_a_statement_that_leaves_days_unread_since_the_last_reading_is_a_coverage_gap(self):
        # The last reading covered up to the 15th; one from the 17th leaves the 16th unread, and a transfer that day
        # would be lost, so nothing is written and the reading is set aside naming both days.
        self.assertTrue(self.read(FakeFlex()))
        before = self.ledger.read_bytes()
        self.assertFalse(self.read(FakeFlex(statements=(self.statement(
            ("900000225", "20270117;100000", "100"), period=("20270117", "20270120")),))))
        self.assertEqual(self.ledger.read_bytes(), before)
        status = self.status()
        self.assertEqual(status["state"], "coverage-gap")
        self.assertIn("20270115", status["reason"])
        self.assertIn("20270117", status["reason"])
        self.assertEqual(self.coverage(), {"from_date": "20270112", "covered_to": "20270114"}, "coverage not moved on")
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000225", "20270117;100000", "100"), period=("20270110", "20270120")),))))
        self.assertIn("900000225", self.payloads())

    def test_a_statement_ending_days_before_the_reading_is_a_coverage_gap(self):
        # The reading is on the 15th, so the last session before it is the 14th. A custom period left in place ends
        # on the 5th: every later evening returns the same window, so transfers after its end would be in no
        # statement. Nothing is written, naming the 5th and the 14th.
        self.assertFalse(self.read(FakeFlex(statements=(self.statement(period=("20270101", "20270105")),))))
        status = self.status()
        self.assertEqual(status["state"], "coverage-gap")
        self.assertIn("20270105", status["reason"])
        self.assertIn("20270114", status["reason"])
        self.assertFalse(self.ledger.exists())
        self.assertFalse(Path(str(self.ledger) + flex.COVERAGE_SUFFIX).exists())

    def test_a_monday_reading_of_a_statement_ending_on_the_friday_is_read(self):
        self.assertTrue(self.read_on(date(2027, 1, 25), "20270122"))

    def test_a_reading_after_a_monday_holiday_of_a_statement_ending_on_the_friday_is_read(self):
        # The 18th is Martin Luther King Day: the last session before the 19th is Friday the 15th.
        self.assertTrue(self.read_on(date(2027, 1, 19), "20270115"))

    def test_a_statement_ending_the_session_before_the_last_one_is_read(self):
        # Whether IBKR's last day is the last business day or one earlier, a nightly reading is not refused.
        self.assertTrue(self.read_on(date(2027, 1, 19), "20270114"))

    def test_a_statement_ending_two_sessions_before_the_last_one_is_a_coverage_gap(self):
        self.assertFalse(self.read_on(date(2027, 1, 19), "20270113"))
        status = self.status()
        self.assertEqual(status["state"], "coverage-gap")
        self.assertIn("20270113", status["reason"])
        self.assertIn("20270115", status["reason"], "the latest day it should end on")
        self.assertIn("period", status["reason"])

    def test_a_reading_on_a_day_the_nyse_calendar_does_not_hold_is_set_aside(self):
        # The calendar holds 2022 to 2030: from 2031 no reading can say whether its statement is current.
        at = datetime(2031, 1, 6, 21, 30, tzinfo=flex.NEW_YORK).astimezone(timezone.utc)
        self.assertFalse(self.read(FakeFlex(statements=(self.statement(period=("20270112", "20270115")),)), now=at))
        status = self.status()
        self.assertEqual(status["state"], "set-aside")
        self.assertIn("20310106", status["reason"], "the day it could not check")
        self.assertIn("NYSE calendar", status["reason"])
        self.assertIn("nyse_calendar.py", status["reason"], "the remedy: extend the calendar")
        self.assertFalse(self.ledger.exists())

    def test_a_saturday_reading_of_a_statement_ending_on_yesterdays_date_is_read(self):
        self.assertTrue(self.read_on(date(2027, 1, 16), "20270115"))

    def test_a_sunday_reading_of_a_statement_ending_on_yesterdays_date_is_read(self):
        self.assertTrue(self.read_on(date(2027, 1, 17), "20270116"))

    def test_a_thanksgiving_week_reading_of_a_statement_ending_on_the_wednesday_is_read(self):
        self.assertTrue(self.read_on(date(2027, 11, 26), "20271124"))

    def test_the_first_reading_reaching_back_to_the_approval_day_is_read(self):
        # The chain's first run was approved on 12 January (New York): a first statement from that day leaves none
        # unread.
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(period=("20270112", "20270115")),))))
        self.assertEqual(self.status()["state"], "read")

    def test_the_first_reading_starting_after_the_approval_day_is_a_coverage_gap(self):
        # Approved 12 January; the reader first reads on 1 March with a 30-day window: a transfer between the two
        # would be in no statement, so nothing is written until one reaches back to the approval day.
        self.assertFalse(self.read(FakeFlex(statements=(self.statement(
            ("900000226", "20270305;100000", "100"), period=("20270301", "20270330")),))))
        status = self.status()
        self.assertEqual(status["state"], "coverage-gap")
        self.assertIn("20270112", status["reason"])
        self.assertIn("20270301", status["reason"])
        self.assertFalse(self.ledger.exists())
        self.assertFalse(Path(str(self.ledger) + flex.COVERAGE_SUFFIX).exists(), "no coverage is kept from it")
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000226", "20270305;100000", "100"), period=("20270112", "20270330")),))))
        self.assertIn("900000226", self.payloads())

    def test_a_lost_coverage_file_is_a_first_reading(self):
        self.assertTrue(self.read(FakeFlex()))
        Path(str(self.ledger) + flex.COVERAGE_SUFFIX).unlink()
        self.assertFalse(self.read(FakeFlex(statements=(self.statement(period=("20270115", "20270118")),))))
        self.assertEqual(self.status()["state"], "coverage-gap")
        self.assertIn("20270112", self.status()["reason"])

    def test_a_statement_without_its_period_is_refused(self):
        for bad in (b'fromDate="20270112" ', b'toDate="20270115" '):
            with self.subTest(bad=bad):
                self.assert_set_aside(fixture("statement.xml").replace(bad, b""), "period")
        self.assert_set_aside(fixture("statement.xml").replace(b'toDate="20270115"', b'toDate="2027-01-15"'),
                              "period")

    def test_bad_cash_coverage_is_preserved_and_referred_to_the_developer(self):
        self.assertTrue(self.read(FakeFlex()))
        path = Path(str(self.ledger) + flex.COVERAGE_SUFFIX)
        for bad in (b"{not json\n", b"\xff\xfe\n"):
            with self.subTest(bad=bad):
                path.write_bytes(bad)
                status = self.assert_set_aside(fixture("statement.xml"), "coverage file",
                                               "leave the file unchanged and tell the developer")
                self.assertNotIn("backup", status["reason"])
                self.assertEqual(path.read_bytes(), bad)
        with self.subTest(bad="read error"):
            path.unlink()
            path.mkdir()
            status = self.assert_set_aside(fixture("statement.xml"), "coverage file", "cannot be read",
                                           "leave the file unchanged and tell the developer")
            self.assertNotIn("backup", status["reason"])
            self.assertTrue(path.is_dir())
            path.rmdir()

    def test_transfers_between_two_snapshots_count_toward_the_equity_before_the_next(self):
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 1000.0),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000204", "20270114;100000", "5000"), ("900000205", "20270114;110000", "-2000")),))))
        self.assertEqual({k: (v["equity_before"], v.get("equity_before_basis")) for k, v in self.payloads().items()},
                         {"900000204": (1000.0, None), "900000205": (6000.0, None)})

    def test_a_transfer_already_in_the_ledger_counts_toward_a_later_one(self):
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 1000.0),))
        self.read(FakeFlex(statements=(self.statement(("900000204", "20270114;100000", "5000")),)))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000204", "20270114;100000", "5000"), ("900000205", "20270114;110000", "-2000")),))))
        self.assertEqual(self.payloads()["900000205"]["equity_before"], 6000.0)

    def test_a_transfer_before_the_close_takes_the_previous_close(self):
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000206", "20270114;153000", "100")),))))
        self.assertEqual((self.payloads()["900000206"]["equity_before"],
                          self.payloads()["900000206"].get("equity_before_basis")), (8530.0, None))

    def test_a_transfer_after_the_close_takes_that_days_snapshot_less_itself(self):
        # The post-close reading is stamped 16:00 but read later: that day's snapshot already holds the transfer.
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000207", "20270114;163000", "100")),))))
        self.assertEqual(self.payloads()["900000207"], {
            "as_of": "2027-01-14T21:30:00Z", "amount": 100.0, "equity_before": 10930.0, "currency": "USD",
            "transaction_id": "900000207", "equity_before_basis": "same-day-snapshot-less-amount"})

    def test_a_transfer_at_the_close_takes_that_days_snapshot_less_itself(self):
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000213", "20270114;160000", "100")),))))
        self.assertEqual((self.payloads()["900000213"]["equity_before"],
                          self.payloads()["900000213"].get("equity_before_basis")),
                         (10930.0, "same-day-snapshot-less-amount"))

    def test_a_transfer_in_another_currency_sets_the_reader_aside(self):
        self.assert_set_aside(self.statement(("900000208", "20270115;101500", "100", "EUR")), "900000208", "EUR")

    def test_a_transfer_of_nothing_sets_the_reader_aside(self):
        self.assert_set_aside(self.statement(("900000209", "20270115;101500", "0")), "900000209", "of nothing")

    def test_a_withdrawal_to_zero_sets_the_reader_aside(self):
        self.assert_set_aside(self.statement(("900000210", "20270115;101500", "-11030")), "900000210", "zero")

    def test_a_deposit_that_would_be_written_as_zero_sets_the_reader_aside(self):
        self.assert_set_aside(self.statement(("900000240", "20270114", "1e-400")),
                              "900000240", "1E-400", "exactly")

    def test_a_deposit_that_would_be_rounded_to_1_005_sets_the_reader_aside(self):
        self.assert_set_aside(self.statement(("900000241", "20270114", "1.0049999999999999")),
                              "900000241", "1.0049999999999999", "exactly")

    def test_a_withdrawal_the_ledger_cannot_hold_exactly_sets_the_reader_aside(self):
        self.assert_set_aside(self.statement(("900000242", "20270114", "-1.0049999999999999")),
                              "900000242", "-1.0049999999999999", "exactly")

    def test_a_deposit_past_float_range_sets_the_reader_aside(self):
        self.assert_set_aside(self.statement(("900000243", "20270114", "1e400")),
                              "900000243", "1E+400", "exactly")

    def test_equity_before_a_transfer_the_ledger_cannot_hold_exactly_sets_the_reader_aside(self):
        statement = self.statement(("900000244", "20270114;100000", "0.0000000000001"),
                                   ("900000245", "20270114;110000", "-100"))
        self.assert_set_aside(statement, "900000245", "8530.0000000000001", "exactly")

    def assert_cash_refused(self, statement, *said):
        """The cash ledger and its period stand still while the statement's costs are read (ADR 0019)."""
        coverage = Path(str(self.ledger) + flex.COVERAGE_SUFFIX)
        before = coverage.read_bytes() if coverage.exists() else None
        self.assert_set_aside(statement, *said)
        self.assertEqual(coverage.read_bytes() if coverage.exists() else None, before)
        self.assertEqual(self.costs_status()["state"], "read")

    def test_a_later_inexact_amount_is_named_before_the_earlier_equity_is_calculated(self):
        statement = self.statement(("900000247", "20270114;163000", "100"),
                                   ("900000248", "20270114;170000", "1.0049999999999999"))
        self.assert_cash_refused(statement, "amount of transfer 900000248", "1.0049999999999999", "exactly")

    def test_an_amount_beyond_decimal_range_sets_aside_only_cash(self):
        self.assert_cash_refused(self.statement(("900000249", "20270114", "1e1000000")),
                                 "amount of transfer 900000249", "1E+1000000", "exactly")
        self.assertEqual(self.costs_status()["costs_written"], 4)

    def test_equity_after_a_deposit_must_be_finite_for_the_engine(self):
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 1e308),))
        self.assert_cash_refused(self.statement(("900000250", "20270114", "1e308")),
                                 "transfer 900000250", "finite")

    def test_a_ledger_with_overflowing_equity_after_a_deposit_is_refused(self):
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000250", "20270114", "100")),))))
        record, = self.records()
        record["payload"].update(equity_before=1e308, amount=1e308)
        self.ledger.write_text(json.dumps(record) + "\n")
        with self.assertRaisesRegex(flex.StatementRefused, "transfer 900000250"):
            flex.read_ledger(self.ledger)
        self.assert_cash_refused(self.statement(("900000251", "20270115", "100")),
                                 "line 1", "transfer 900000250")

    def test_previous_close_plus_a_tiny_deposit_is_never_rounded(self):
        statement = self.statement(("900000252", "20270114;100000", "1e-25"),
                                   ("900000253", "20270114;110000", "-100"))
        for _ in range(2):
            self.assert_cash_refused(statement, "equity before transfer 900000253", "8530." + "0" * 24 + "1", "exactly")

    def test_a_tiny_deposit_already_in_the_ledger_is_never_lost_from_equity(self):
        first = self.statement(("900000252", "20270114;100000", "1e-25"))
        self.assertTrue(self.read(FakeFlex(statements=(first,))))
        self.assertEqual(self.payloads()["900000252"]["amount"], 1e-25)
        later = self.statement(("900000253", "20270114;110000", "-100"), period=("20270112", "20270116"))
        self.assert_cash_refused(later, "equity before transfer 900000253", "exactly")

    def test_same_day_close_less_a_tiny_deposit_is_never_rounded(self):
        self.assert_cash_refused(self.statement(("900000254", "20270114;163000", "1e-25")),
                                 "equity before transfer 900000254", "11029." + "9" * 25, "exactly")

    def test_next_close_less_an_owner_resolved_tiny_deposit_is_never_rounded(self):
        statement = self.evening_approval().replace(b'amount="2500"', b'amount="1e-25"')
        self.assertFalse(self.read(FakeFlex(statements=(statement,))))
        self.assertEqual(self.status()["ambiguous"], ["900000230"])
        flex.record_resolutions(str(self.ledger), {"900000230": flex.AFTER_APPROVAL})
        self.assert_cash_refused(statement, "equity before transfer 900000230", "9029." + "9" * 25, "exactly")

    def test_decimal_arithmetic_failure_names_the_transfer_and_still_reads_costs(self):
        statement = self.statement(("900000255", "20270114;100000", "2000"),
                                   ("900000256", "20270114;110000", "-100"))
        with localcontext() as context:
            context.Emax = 3
            self.assert_cash_refused(statement, "equity before transfer 900000256", "exactly")

    def test_two_transfers_between_fractional_closes_keep_exact_equities(self):
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 100000.30),
                                            ("s2", "2027-01-14T21:00:00Z", 100000.55)))
        statement = self.statement(("900000257", "20270114;100000", "100.25"),
                                   ("900000258", "20270114;110000", "-100"))
        self.assertTrue(self.read(FakeFlex(statements=(statement,))))
        self.assertEqual([r["payload"]["equity_before"] for r in self.records()], [100000.30, 100100.55])

    def test_a_long_snapshot_decimal_is_never_shortened_to_fit_the_next_equity(self):
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 22969.469999999998),))
        statement = self.statement(("900000257", "20270114;100000", "100.01"),
                                   ("900000258", "20270114;110000", "-100"))
        self.assert_cash_refused(statement, "equity before transfer 900000258", "23069.479999999998", "exactly")

    def test_an_integer_snapshot_must_fit_before_any_transfer_adjustment(self):
        # Subtracting one from the first value would conceal the inexact basis (ADR 0019). The last equals
        # its float, but the float's shortest decimal, as the engine reads it, is 1000000000000000100.
        for value in (9007199254740993, 10 ** 23, 10 ** 400, 1000000000000000128):
            with self.subTest(value=value):
                self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-14T21:00:00Z", value),))
                _, snapshots = flex.read_chain(str(self.log))
                self.assertEqual(snapshots[0][1], value)
                self.assert_cash_refused(self.statement(("900000259", "20270114;163000", "1")),
                                         "transfer 900000259", "net liquidation", str(value), "exactly")

    def test_a_previous_close_integer_beyond_float_precision_is_not_rounded(self):
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 9007199254740993),))
        self.assert_cash_refused(self.statement(("900000260", "20270114", "10")),
                                 "transfer 900000260", "9007199254740993", "exactly")

    def test_an_exact_large_integer_snapshot_is_usable(self):
        self.chain("2027-01-12T14:00:00Z", (("s1", "2027-01-13T21:00:00Z", 9007199254740994),))
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(("900000261", "20270114", "10")),))))
        self.assertEqual(self.payloads()["900000261"]["equity_before"], 9007199254740994)

    def test_cash_ledger_amount_and_equity_tokens_must_round_trip_exactly(self):
        first = self.statement(("900000262", "20270114", "1.005"))
        self.assertTrue(self.read(FakeFlex(statements=(first,))))
        good = self.ledger.read_text()
        later = self.statement(("900000262", "20270114", "1.005"), ("900000263", "20270114;120000", "10"),
                               period=("20270112", "20270116"))
        for field, original in (("amount", "1.005"), ("equity_before", "8530.0")):
            for token in ("1.0049999999999999", "9007199254740993", "1e-400", "1e1000000", "1." + "0" * 63):
                with self.subTest(field=field, token=token):
                    self.ledger.write_text(good.replace('"{}":{}'.format(field, original),
                                                        '"{}":{}'.format(field, token)))
                    with self.assertRaisesRegex(flex.StatementRefused, "transfer 900000262"):
                        flex.read_ledger(self.ledger)
                    self.assert_cash_refused(later, "line 1", "transfer 900000262")

    def test_equivalent_cash_ledger_numbers_are_kept_as_written(self):
        statement = self.statement(("900000262", "20270114", "1.005"))
        self.assertTrue(self.read(FakeFlex(statements=(statement,))))
        line = self.ledger.read_text().replace('"amount":1.005', '"amount":1.0050').replace(
            '"equity_before":8530.0', '"equity_before":8530')
        self.ledger.write_text(line)
        self.assertTrue(self.read(FakeFlex(statements=(statement,))))
        self.assertEqual(self.ledger.read_text(), line)

    def test_an_exact_deposit_is_written(self):
        statement = self.statement(("900000246", "20270114", "1000.25"))
        self.assertTrue(self.read(FakeFlex(statements=(statement,))))
        self.assertEqual(self.payloads()["900000246"]["amount"], 1000.25)

    def test_a_type_the_reader_does_not_know_is_counted_and_said(self):
        self.assertTrue(self.read(FakeFlex(statements=(self.statement(
            ("900000211", "20270115;101500", "5", "USD", "Bond Interest Received"),
            ("900000212", "20270115;101600", "6", "USD", "Bond Interest Received")),))))
        self.assertEqual(self.status()["unknown_types"], {"Bond Interest Received": 2})
        self.assertIn("Bond Interest Received", self.out.getvalue())
        self.assertFalse(self.ledger.exists())

    def test_a_reading_says_running_before_it_asks_ibkr(self):
        # A reading killed part way (its unit's timeout) leaves "running", never the previous evening's "read".
        seen = []

        def get(url, params):
            seen.append(self.status())
            return FakeFlex()(url, params)
        self.read(get)
        self.assertEqual((seen[0]["state"], seen[0]["checked_at"]), ("running", "2027-01-16T02:30:00Z"))
        self.assertEqual(self.status()["state"], "read")

    def test_a_rejected_token_sets_the_reader_aside_and_writes_nothing(self):
        self.assertFalse(self.read(FakeFlex(send="send_expired.xml")))
        self.assertFalse(self.ledger.exists())
        status = self.status()
        self.assertEqual((status["state"], status["code"]), ("set-aside", "1012"))
        self.assertIn("token expired: generate a new one with that account's paper login", status["reason"])
        self.assertNotIn(TOKEN, json.dumps(status) + self.out.getvalue())

    def test_a_service_error_sets_the_reader_aside(self):
        self.assertFalse(self.read(FakeFlex(send="send_busy.xml")))
        self.assertEqual((self.status()["state"], self.status()["code"]), ("set-aside", "1009"))

    def test_a_statement_for_another_account_writes_nothing(self):
        self.assertFalse(self.read(FakeFlex(statements=("other_account.xml",))))
        self.assertFalse(self.ledger.exists())
        self.assertNotIn("DU0000999", json.dumps(self.status()) + self.out.getvalue())

    def test_a_statement_with_no_cash_section_writes_nothing(self):
        self.assertFalse(self.read(FakeFlex(statements=("no_cash_section.xml",))))
        self.assertIn("Cash Transactions", self.status()["reason"])

    def test_a_malformed_statement_writes_nothing(self):
        self.assertFalse(self.read(FakeFlex(statements=("truncated.xml",))))
        self.assertFalse(self.ledger.exists())

    def test_a_torn_ledger_is_never_appended_to(self):
        self.read(FakeFlex())
        whole = self.ledger.read_bytes()
        self.ledger.write_bytes(whole[:-5])
        self.assert_set_aside(fixture("statement.xml"), "whole line")

    def test_a_ledger_not_utf8_is_refused_by_name_and_never_appended_to(self):
        # A later line's bad byte, one inside a transaction ID and so valid JSON once replaced, and a torn character.
        self.read(FakeFlex(statements=(self.statement(("900000101", "20270114", "2500")),)))
        good = self.ledger.read_bytes()
        for name, raw in (("no text at all", b"\xff\xfe\n"), ("a byte in an ID", good.replace(b"900000101", b"9000\xff0101")),
                          ("a byte on the second line", good + b"\xff\n"), ("half a character", good + b"\xc3\n")):
            with self.subTest(name):
                self.ledger.write_bytes(raw)
                with self.assertRaises(flex.StatementRefused) as refused:
                    flex.read_ledger(str(self.ledger))
                self.assertIn("the ledger {} is not UTF-8 text".format(self.ledger), str(refused.exception))
                self.assert_set_aside(fixture("statement.xml"), str(self.ledger), "UTF-8")
        self.ledger.write_bytes(good)
        self.assertTrue(self.read(FakeFlex()), "put back, the ledger is read and appended to again")
        self.assertEqual(len(self.records()), 2)

    def test_a_ledger_holding_valid_text_past_ascii_is_read_and_kept(self):
        # U+FFFD written in the file is valid text: only bytes that are not UTF-8 refuse the ledger.
        self.read(FakeFlex(statements=(self.statement(("900000101", "20270114", "2500")),)))
        good = self.ledger.read_bytes()
        for text in ("\u00e9\u20ac", "\U0001f4b0", "\ufffd"):
            with self.subTest(text):
                kept = good.replace(b"900000101", b"9" + text.encode("utf-8"))
                self.ledger.write_bytes(kept)
                self.assertEqual(list(flex.read_ledger(str(self.ledger))), ["ibkr-flex:9" + text])
                self.assertTrue(self.read(FakeFlex()))
                self.assertTrue(self.ledger.read_bytes().startswith(kept), "what was there is kept byte for byte")

    def test_a_ledger_line_holding_half_a_surrogate_pair_is_never_appended_to(self):
        # The engine's decoder refuses the same lines: it would read the half as U+FFFD, another transaction ID.
        self.read(FakeFlex(statements=(self.statement(("900000101", "20270114", "2500")),)))
        good = self.ledger.read_text()
        for half in HALF_PAIRS:
            with self.subTest(half):
                self.ledger.write_text(good + good.replace("900000101", "9" + half))
                self.assert_set_aside(fixture("statement.xml"),
                                      "{} line 2 is not a cash movement".format(self.ledger))
        for escaped, text in WHOLE_TEXT:
            with self.subTest(escaped):
                self.ledger.write_text(good.replace("900000101", "9" + escaped))
                self.assertEqual(list(flex.read_ledger(str(self.ledger))), ["ibkr-flex:9" + text])

    def test_a_costs_line_holding_half_a_surrogate_pair_is_never_appended_to(self):
        self.read(FakeFlex())
        good = self.costs_ledger.read_text()
        restated = json.loads(good.splitlines()[3])
        restated.update(id=restated["id"] + ":restated:1", note="restated: was HERE")
        noted = good + json.dumps(restated) + "\n"
        for half in HALF_PAIRS:
            for name, text, line in (("an ID", good.replace("900000107", "9" + half), 4),
                                     ("a note", noted.replace("HERE", half), 5)):
                with self.subTest(half, where=name):
                    self.costs_ledger.write_text(text)
                    self.assert_costs_set_aside(fixture("statement.xml"),
                                                "{} line {} is not a cost".format(self.costs_ledger, line))
        for escaped, text in WHOLE_TEXT:
            with self.subTest(escaped):
                self.costs_ledger.write_text(noted.replace("900000107", "9" + escaped).replace("HERE", escaped))
                self.assertIn("ibkr-flex:9" + text, flex.read_costs(str(self.costs_ledger)))

    def test_a_ledger_value_not_as_the_reader_writes_it_sets_the_reader_aside_naming_its_line(self):
        self.read(FakeFlex())
        good = self.ledger.read_text().splitlines()
        for field, value in (("amount", "2500"), ("amount", True), ("amount", 0), ("equity_before", None),
                             ("equity_before", "8530"), ("equity_before", -1), ("currency", "usd"),
                             ("currency", 840), ("equity_before_basis", "a guess")):
            with self.subTest(field=field, value=value):
                record = json.loads(good[1])
                record["payload"][field] = value
                self.ledger.write_text(good[0] + "\n" + json.dumps(record) + "\n")
                self.assert_set_aside(fixture("statement.xml"), "line 2")

    def test_a_ledger_value_that_is_not_finite_sets_the_reader_aside(self):
        self.read(FakeFlex())
        good = self.ledger.read_text().splitlines()
        self.ledger.write_text(good[0].replace('"amount":2500.0', '"amount":NaN') + "\n")
        self.assert_set_aside(fixture("statement.xml"), "line 1")

    def test_a_ledger_not_as_the_reader_writes_it_is_never_appended_to(self):
        self.ledger.write_text('{"id": "something else"}\n')
        self.assertFalse(self.read(FakeFlex()))
        self.assertEqual(self.ledger.read_text(), '{"id": "something else"}\n')
        self.assertIn("ledger", self.status()["reason"])

    def test_a_field_written_twice_in_the_ledger_sets_the_reader_aside_and_is_never_appended_to(self):
        self.read(FakeFlex(statements=(self.statement(("900000101", "20270114", "2500")),)))
        good = self.ledger.read_text()
        for name, line in damaged_lines(good.rstrip("\n"), '"amount":2500.0', "5.0"):
            with self.subTest(name):
                self.ledger.write_text(line + "\n")
                self.assert_set_aside(fixture("statement.xml"), "line 1 is not a cash movement")
        self.ledger.write_text(good)
        self.assertTrue(self.read(FakeFlex()), "put back, the ledger is read and appended to again")
        self.assertEqual(len(self.records()), 2)

    def test_a_ledger_line_whose_transaction_id_reads_as_a_restatement_is_never_appended_to(self):
        self.read(FakeFlex(statements=(self.statement(("900000101", "20270114", "2500")),)))
        good = self.ledger.read_text()
        for suffix in (":restated:1", ":restated:x", ":restated:"):
            with self.subTest(suffix):
                self.ledger.write_text(good.replace("900000101", "900000101" + suffix))
                self.assert_set_aside(fixture("statement.xml"), "line 1 is not a cash movement")

    def test_a_ledger_value_not_written_as_the_reader_writes_it_is_never_appended_to(self):
        # The engine's decoder refuses the same lines (internal/event DecodeFlexLedgerLine).
        self.read(FakeFlex(statements=(self.statement(("900000101", "20270114", "2500")),)))
        good = self.ledger.read_text()
        for old, new in (('"source":', '"note":null,"source":'), ('"source":', '"note":"","source":'),
                         ('"currency":', '"equity_before_basis":null,"currency":'),
                         ('"currency":', '"equity_before_basis":"","currency":'),
                         ('"USD"', '"usd"'), ('"USD"', '"USDT"'),
                         ("T05:00:00Z", "T00:00:00-05:00"), ("T05:00:00Z", "T05:00:00+00:00"),
                         ("T05:00:00Z", "T05:00:00.000Z"), ("2027-01-14T05:00:00Z", "0001-01-01T00:00:00Z")):
            with self.subTest(new):
                self.assertIn(old, good)
                if "basis" in new:  # this ledger may state one already
                    good_line = re.sub(r',"equity_before_basis":"[^"]*"', "", good)
                else:
                    good_line = good
                self.ledger.write_text(good_line.replace(old, new))
                self.assert_set_aside(fixture("statement.xml"), "line 1 is not a cash movement")

    def test_every_form_of_line_is_byte_for_byte_the_one_the_engines_decoder_is_tested_on(self):
        # internal/event TestTheCashLedgerTheReaderWritesIsRead decodes the same file, so the two sides cannot drift.
        lines = []
        for basis in (None,) + flex.BASES:
            for note in (None,) + flex.NOTES:
                posting = flex.Posting(str(900000401 + len(lines)), flex.TRANSFER, "Deposits/Withdrawals",
                                       datetime(2027, 1, 14, 5, len(lines), tzinfo=timezone.utc),
                                       Decimal("2500" if note is None else "-400.50"), "USD", False)
                lines.append(flex._line(flex._record(posting, Decimal("20000.25"), "USD", basis, note)))
        self.ledger.write_text("".join(lines))
        self.assertEqual(self.ledger.read_bytes(), fixture("cash-movements.jsonl"))
        self.assertEqual(len(flex.read_ledger(self.ledger)), 9)

    def test_a_transfer_whose_id_reads_as_a_restatement_is_refused_and_the_costs_still_read(self):
        # Its record would share an ID with a cost's restatement, and the engine journals both ledgers by ID.
        self.assert_set_aside(self.statement(("900000107:restated:1", "20270114", "2500"),
                                             ("900000102", "20270115;101500", "-400.50")),
                              "900000107:restated:1", "restatement")
        self.assertFalse(self.ledger.exists(), "no transfer of the statement is written")
        self.assertEqual(self.costs_status()["state"], "read")
        self.assertEqual(len(self.costs()), 4)

    def costs(self):
        return [json.loads(line) for line in self.costs_ledger.read_text().splitlines()]

    @property
    def costs_ledger(self):
        return self.dir / "costs.jsonl"

    def test_each_commission_fee_and_interest_posting_is_one_cost_record_beside_the_cash_ledger(self):
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.costs(), [
            {"id": "ibkr-flex:900000104", "type": "account.cost", "schema_version": 1,
             "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
             "payload": {"kind": "interest-paid", "amount": -3.21, "currency": "USD",
                         "as_of": "2027-01-13T05:00:00Z", "transaction_id": "900000104"}},
            {"id": "ibkr-flex:900000105", "type": "account.cost", "schema_version": 1,
             "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
             "payload": {"kind": "interest-received", "amount": 0.42, "currency": "USD",
                         "as_of": "2027-01-13T05:00:00Z", "transaction_id": "900000105"}},
            {"id": "ibkr-flex:900000106", "type": "account.cost", "schema_version": 1,
             "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
             "payload": {"kind": "commission", "amount": -1.0, "currency": "USD",
                         "as_of": "2027-01-13T05:00:00Z", "transaction_id": "900000106"}},
            {"id": "ibkr-flex:900000107", "type": "account.cost", "schema_version": 1,
             "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
             "payload": {"kind": "fee", "amount": -10.0, "currency": "USD",
                         "as_of": "2027-01-13T05:00:00Z", "transaction_id": "900000107"}},
        ], "dividends are not costs; the transfers stay in the cash ledger")
        self.assertEqual(self.costs_status()["costs_written"], 4)

    def test_the_cost_payload_is_the_one_the_engine_decodes(self):
        # internal/event's TestTheIBKRAdapterPayloadsDecodeAndValidate reads this file at version 1.
        self.read(FakeFlex())
        self.assertEqual(self.costs()[2]["payload"], json.loads((TESTDATA / "cost.json").read_text()))

    def test_a_second_reading_writes_no_cost_twice(self):
        self.read(FakeFlex())
        first = self.costs_ledger.read_bytes()
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.costs_ledger.read_bytes(), first)
        self.assertEqual(self.costs_status()["costs_written"], 0)

    def test_a_later_statement_adds_only_the_new_cost(self):
        self.read(FakeFlex())
        later = fixture("statement.xml").replace(
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees"',
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees" dateTime="20270115" '
            b'amount="-2.50" transactionID="900000120" levelOfDetail="DETAIL"/>\n'
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees"')
        self.read(FakeFlex(statements=(later,)))
        self.assertEqual([r["id"] for r in self.costs()][-1], "ibkr-flex:900000120")
        self.assertEqual(len(self.costs()), 5)

    def test_a_cost_the_ledger_cannot_take_sets_the_costs_aside_and_holds_coverage_back(self):
        self.read(FakeFlex())
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")
        before = self.costs_ledger.read_bytes()
        later = fixture("statement.xml").replace(
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees"',
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees" dateTime="20270114" '
            b'amount="-2.50" transactionID="900000120" levelOfDetail="DETAIL"/>\n'
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees"')
        full = unittest.mock.patch.object(flex, "_append", side_effect=OSError(errno.ENOSPC, "No space left"))
        with full:
            self.assertFalse(self.read(FakeFlex(statements=(later,))))
        self.assertEqual(self.costs_status()["state"], "set-aside")
        self.assertIn("No space left", self.costs_status()["reason"])
        self.assertEqual(self.costs_ledger.read_bytes(), before, "nothing written")
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270113", "the cost is read again")
        self.assertEqual(self.status()["state"], "read", "the transfers are still recorded")

    def costs_status(self):
        return json.loads(Path(str(self.costs_ledger) + flex.STATUS_SUFFIX).read_text())

    def test_a_failed_running_status_holds_cost_coverage_back(self):
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")
        xml = self.statement(("900000120", "20270113", "-2", "USD", "Other Fees"))
        with self.fail_running_status(self.costs_ledger):
            self.assert_costs_set_aside(xml, "running status failed")
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270113", state="coverage-gap")

    def seed_costs_for_late_fee(self):
        """Costs read through Jan 14, then a new fee posted on Jan 13."""
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")
        return self.statement(("900000120", "20270113", "-2", "USD", "Other Fees"))

    def assert_costs_need_approval_day(self):
        self.assertFalse(Path(str(self.costs_ledger) + flex.COVERAGE_SUFFIX).exists())
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270112", state="coverage-gap")

    def test_a_costs_ledger_with_bad_utf8_removes_coverage(self):
        xml = self.seed_costs_for_late_fee()
        kept = self.costs_ledger.read_bytes()
        self.costs_ledger.write_bytes(b"\xff\xfe\n")
        self.assert_costs_set_aside(xml, "UTF-8", "coverage removed")
        self.costs_ledger.write_bytes(kept)
        self.assert_costs_need_approval_day()

    def test_a_costs_ledger_read_error_removes_coverage(self):
        xml = self.seed_costs_for_late_fee()
        with unittest.mock.patch.object(flex, "read_costs", side_effect=OSError("costs read failed")):
            self.assert_costs_set_aside(xml, "costs read failed", "coverage removed")
        self.assert_costs_need_approval_day()

    def test_unreadable_costs_coverage_is_removed(self):
        xml = self.seed_costs_for_late_fee()
        Path(str(self.costs_ledger) + flex.COVERAGE_SUFFIX).write_text("{")
        status = self.assert_costs_set_aside(xml, "coverage file", "not as this reader writes it",
                                             "coverage removed: the next reading must reach back to the first "
                                             "run's approval day")
        self.assertNotIn("put it back from a backup", status["reason"])
        self.assert_costs_need_approval_day()

    def test_a_costs_read_error_with_coverage_already_absent_keeps_the_original_reason(self):
        self.costs_ledger.write_bytes(b"\xff\xfe\n")
        with unittest.mock.patch.object(flex.os, "unlink", wraps=os.unlink) as unlink:
            status = self.assert_costs_set_aside(fixture("statement.xml"), "UTF-8")
        self.assertNotIn(unittest.mock.call(str(self.costs_ledger) + flex.COVERAGE_SUFFIX), unlink.call_args_list)
        self.assertNotIn("could not durably remove stale coverage", status["reason"])
        self.assertNotIn("coverage removed", status["reason"])
        self.assertNotIn("coverage kept", status["reason"])

    def test_missing_coverage_after_a_successful_read_is_a_removal_failure(self):
        path = str(self.costs_ledger) + flex.COVERAGE_SUFFIX
        with self.assertRaises(flex.StatementRefused) as caught:
            flex._remove_coverage_and_refuse(path, "ledger read failed")
        self.assertIn("could not durably remove stale coverage", str(caught.exception))
        self.assertNotIn("coverage removed", str(caught.exception))

    def test_removing_already_absent_coverage_still_requires_a_directory_sync(self):
        path = str(self.costs_ledger) + flex.COVERAGE_SUFFIX
        with unittest.mock.patch.object(flex, "_sync_directory", side_effect=OSError("sync failed")) as sync:
            with self.assertRaises(flex.StatementRefused) as caught:
                flex._remove_coverage_and_refuse(path, "coverage read failed", missing_ok=True)
        self.assertEqual(str(caught.exception), "coverage read failed (could not durably remove stale coverage: "
                                               "sync failed)")
        sync.assert_called_once_with(str(self.dir))

    def test_a_failed_unlink_after_a_costs_coverage_read_error_reports_both_failures(self):
        xml = self.seed_costs_for_late_fee()
        path = Path(str(self.costs_ledger) + flex.COVERAGE_SUFFIX)
        path.write_bytes(b"\xff\xfe\n")
        with unittest.mock.patch.object(flex, "read_costs", side_effect=OSError("costs read failed")) as read, \
                unittest.mock.patch.object(flex.os, "unlink", side_effect=OSError("unlink failed")):
            status = self.assert_costs_set_aside(xml, "UTF-8", "could not durably remove stale coverage",
                                                 "unlink failed")
        self.assertNotIn("coverage removed", status["reason"])
        self.assertNotIn("put it back from a backup", status["reason"])
        read.assert_not_called()
        self.assertEqual(path.read_bytes(), b"\xff\xfe\n")

    def assert_costs_set_aside(self, statement, *said, state="set-aside"):
        """A reading of statement sets aside the costs alone: the cash reading is read and its transfers written."""
        before = self.costs_ledger.read_bytes() if self.costs_ledger.exists() else None
        self.assertFalse(self.read(FakeFlex(statements=(statement,))), "a costs reading set aside fails the unit")
        self.assertEqual(self.costs_ledger.read_bytes() if self.costs_ledger.exists() else None, before,
                         "the costs ledger is untouched")
        self.assertEqual(self.status()["state"], "read", "the costs never stop the cash reading")
        status = self.costs_status()
        self.assertEqual(status["state"], state)
        for text in said:
            self.assertIn(text, status["reason"])
        return status

    def restated_statement(self, amount="-11"):
        """The fixture statement with cost 900000107 stated at amount, and a new deposit beside it."""
        changed = fixture("statement.xml").replace(b'amount="-10" transactionID',
                                                   'amount="{}" transactionID'.format(amount).encode())
        return changed.replace(
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Dividends"',
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Deposits/Withdrawals" '
            b'dateTime="20270115;120000" amount="100" transactionID="900000130" levelOfDetail="DETAIL"/>\n'
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Dividends"')

    def test_a_known_cost_restated_is_recorded_and_the_same_reading_reads_on(self):
        self.read(FakeFlex())
        before = self.costs()
        changed = self.restated_statement()
        later = changed.replace(
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees"',
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees" dateTime="20270115" '
            b'amount="-2.50" transactionID="900000120" levelOfDetail="DETAIL"/>\n'
            b'<CashTransaction accountId="DU0000001" currency="USD" type="Other Fees"')
        self.assertTrue(self.read(FakeFlex(statements=(later,))), "a restatement does not fail the reading")
        self.assertEqual(self.status()["state"], "read")
        self.assertIn("ibkr-flex:900000130", [r["id"] for r in self.records()], "the new deposit is still recorded")
        status = self.costs_status()
        self.assertEqual(status["state"], "read", "the same reading reads on")
        self.assertEqual(status["covered_to"], "20270114", "and advances the period")
        self.assertEqual(status["costs_written"], 1, "the other new cost is written in the same reading")
        self.assertEqual(status["restated"], 1)
        self.assertIn("900000107", self.out.getvalue(), "the restatement is said once as a notice")
        self.assertEqual(self.costs()[:len(before)], before, "a record once written is never changed")
        self.assertEqual(self.costs()[len(before):], [
            {"id": "ibkr-flex:900000107:restated:1", "type": "account.cost", "schema_version": 1,
             "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
             "payload": {"kind": "fee", "amount": -11.0, "currency": "USD",
                         "as_of": "2027-01-13T05:00:00Z", "transaction_id": "900000107"},
             "note": "restated: was fee -10.0 USD on 2027-01-13T05:00:00Z, now fee -11.0 USD on 2027-01-13T05:00:00Z"},
            self.costs()[-1],
        ], "the restatement names the old and the new value; the latest counts")
        self.assertEqual(self.costs()[-1]["id"], "ibkr-flex:900000120")
        self.assertTrue(self.read(FakeFlex(statements=(later,))), "the next reading reads on")
        self.assertEqual(self.costs_status().get("restated", 0), 0, "and says nothing more of it")
        self.assertEqual(len(self.costs()), len(before) + 2, "the restated value is now the ledger's")
        again = later.replace(b'amount="-11" transactionID', b'amount="-12" transactionID')
        self.assertTrue(self.read(FakeFlex(statements=(again,))))
        self.assertIn("ibkr-flex:900000107:restated:2", [r["id"] for r in self.costs()])

    def test_a_cost_restated_to_zero_is_a_reversal_both_readers_accept(self):
        self.read(FakeFlex())
        before = self.costs()
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement("0"),))), "a reversal does not fail")
        status = self.costs_status()
        self.assertEqual((status["state"], status["restated"]), ("read", 1))
        reversal = self.costs()[len(before)]
        self.assertEqual((reversal["id"], reversal["payload"]["amount"]), ("ibkr-flex:900000107:restated:1", 0.0))
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement("0"),))), "the next reading reads it")
        self.assertEqual(self.costs_status().get("restated", 0), 0, "and does not record it again")
        self.assertEqual(len(self.costs()), len(before) + 1)
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement("-12"),))), "and can be restated again")
        self.assertIn("ibkr-flex:900000107:restated:2", [r["id"] for r in self.costs()])

    def test_a_new_cost_of_zero_is_never_read_as_written(self):
        self.read(FakeFlex())
        lines = self.costs_ledger.read_text().splitlines()
        zero = json.loads(lines[0])
        zero["payload"]["amount"] = 0.0
        self.costs_ledger.write_text("".join(json.dumps(r) + "\n" for r in [zero] + [json.loads(x) for x in lines[1:]]))
        self.assert_costs_set_aside(fixture("statement.xml"), "not a cost as this reader writes it")

    def test_a_cost_restated_past_a_float_sets_the_costs_aside_writing_nothing(self):
        self.read(FakeFlex())
        status = self.assert_costs_set_aside(self.restated_statement("1e999"), "900000107")
        self.assertNotIn("not a cost as this reader writes it", status["reason"])
        self.assertTrue(self.read(FakeFlex()), "the ledger is still one both readers accept")

    # Amounts the ledger's JSON number cannot hold exactly: one that underflows to 0, one that a float makes the
    # same as -1.005, and one with more places than a float carries.
    INEXACT_AMOUNTS = ("1e-400", "-1.0049999999999999", "-1234567890.12345678901")

    def test_a_refused_new_cost_after_coverage_never_advances_it(self):
        self.assertTrue(self.read(FakeFlex()))
        xml = self.statement(("900000120", "20270116;230000", "1e-400", "USD", "Other Fees"),
                             period=("20270113", "20270117"))
        self.assert_costs_set_aside(xml, "900000120", "exactly")
        self.assertEqual(self.coverage(self.costs_ledger),
                         {"from_date": "20270112", "covered_to": "20270114"})
        self.assertEqual(self.coverage()["covered_to"], "20270116")
        self.assert_costs_set_aside(self.empty_statement("20270117", "20270118"), "20270115",
                                    state="coverage-gap")
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.new_costs(flex.parse_statement(xml, ACCOUNT), {}, datetime(2027, 1, 12, tzinfo=flex.NEW_YORK))
        self.assertIsInstance(caught.exception, flex.AmountRefused)
        self.assertIn("900000120", str(caught.exception))

    def test_a_pre_approval_new_cost_is_not_held_but_a_restatement_to_before_approval_is(self):
        self.assertTrue(self.read(FakeFlex()))
        original = self.costs_ledger.read_bytes()
        xml = self.statement(("900000120", "20270111;230000", "1e-400", "USD", "Other Fees"),
                             period=("20270111", "20270115"))
        self.assertTrue(self.read(FakeFlex(statements=(xml,))))
        self.assertEqual(self.costs_ledger.read_bytes(), original)
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")

        correction = xml.replace(b'20270113" amount="-10"', b'20270111" amount="1e-400"')
        self.assert_costs_set_aside(correction, "900000107", "recorded: fee -10.0 USD")
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270110")
        self.assert_costs_set_aside(self.empty_statement("20270112", "20270115"), "20270111",
                                    state="coverage-gap")

    def test_a_refused_cost_restatement_leaving_the_window_is_a_gap_until_read_exactly(self):
        self.assertTrue(self.read(FakeFlex()))
        original = self.costs_ledger.read_bytes()
        self.assert_costs_set_aside(self.restated_statement("1e-400"), "900000107", "recorded: fee -10.0 USD")
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270113", state="coverage-gap")
        self.assertEqual(self.coverage(self.costs_ledger),
                         {"from_date": "20270112", "covered_to": "20270112"})
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement("-11"),))))
        self.assertEqual(self.costs_status()["restated"], 1)
        corrected = self.costs_ledger.read_bytes()
        self.assertTrue(corrected.startswith(original))
        correction, = corrected[len(original):].splitlines()
        record = json.loads(correction)
        self.assertEqual((record["id"], record["payload"]["amount"]), ("ibkr-flex:900000107:restated:1", -11))
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement("-11"),))))
        self.assertEqual(self.costs_ledger.read_bytes(), corrected)
        latest = flex.read_costs(str(self.costs_ledger)).values()
        self.assertEqual(sum(Decimal(str(r["payload"]["amount"])) for r in latest), Decimal("-14.79"))

    def test_a_stale_statement_with_an_inexact_cost_correction_holds_cost_coverage(self):
        self.assertTrue(self.read(FakeFlex()))
        original = self.costs_ledger.read_bytes()
        xml = self.statement().replace(b'amount="-10"', b'amount="1e-400"')
        self.assertFalse(self.read(FakeFlex(statements=(xml,)), now=datetime(2027, 1, 21, 12, tzinfo=timezone.utc)))
        self.assertEqual(self.costs_status()["state"], "coverage-gap")
        self.assertIn("ends on 20270115", self.costs_status()["reason"])
        self.assertEqual(self.costs_ledger.read_bytes(), original)
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")

    def test_a_bad_period_holds_costs_coverage_before_its_pending_postings(self):
        for period in (("bad", "20270115"), ("20270112", "bad")):
            with self.subTest(period=period):
                self.assertTrue(self.read(FakeFlex()))
                original = self.costs_ledger.read_bytes()
                xml = self.statement(("900000120", "20270113", "-2", "USD", "Other Fees"), period=period)
                self.assert_set_aside(xml, "fromDate and toDate")
                self.assertEqual(self.costs_status()["state"], "set-aside")
                self.assertEqual(self.costs_ledger.read_bytes(), original)
                self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")

    def test_the_earliest_refused_late_cost_can_be_on_the_first_day(self):
        self.assertTrue(self.read(FakeFlex()))
        xml = self.statement(("900000120", "20270114", "1e-400", "USD", "Other Fees"),
                             ("900000121", "20270112;230000", "1e-400", "USD", "Other Fees"))
        self.assert_costs_set_aside(xml, "900000121", "exactly")
        self.assertEqual(self.coverage(self.costs_ledger),
                         {"from_date": "20270112", "covered_to": "20270111"})
        self.assert_costs_set_aside(self.statement(period=("20270113", "20270116")), "20270112",
                                    state="coverage-gap")

    def test_a_refused_transaction_id_alone_holds_cost_coverage_back(self):
        self.assertTrue(self.read(FakeFlex()))
        xml = self.statement(("900000120:restated:1", "20270113", "-2", "USD", "Other Fees"))
        self.assert_costs_set_aside(xml, "900000120:restated:1")
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270113", state="coverage-gap")

    def test_an_earlier_refused_id_holds_coverage_back_before_a_later_inexact_cost(self):
        self.assertTrue(self.read(FakeFlex()))
        xml = self.statement(("900000120", "20270113", "1e-400", "USD", "Other Fees"),
                             ("900000121:restated:1", "20270112;230000", "-2", "USD", "Other Fees"))
        self.assert_costs_set_aside(xml, "900000121:restated:1")
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270111")

    def hold_cost_restatement(self):
        """Costs read through Jan 14, then the recorded fee 900000107 restated inexactly: costs held to Jan 12
        (docs/manual/reconciliation.md, "Coverage after a refusal")."""
        self.assertTrue(self.read(FakeFlex()))
        original = self.costs_ledger.read_bytes()
        self.assert_costs_set_aside(self.restated_statement("1e-400"), "900000107", "recorded: fee -10.0 USD")
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")
        return original

    def read_at(self, statement, day):
        """A reading at 21:30 New York on day (a date) of statement."""
        at = datetime(day.year, day.month, day.day, 21, 30, tzinfo=flex.NEW_YORK).astimezone(timezone.utc)
        return self.read(FakeFlex(statements=(statement,)), now=at)

    @staticmethod
    def with_period(xml, first, last):
        return xml.replace(b'fromDate="20270112" toDate="20270115"',
                           'fromDate="{}" toDate="{}"'.format(first, last).encode())

    def test_a_held_cost_is_read_by_a_statement_starting_on_the_discarded_day(self):
        # The latest permitted start after a hold is the discarded day itself (covered_to + 1).
        original = self.hold_cost_restatement()
        xml = self.with_period(self.restated_statement("-11"), "20270113", "20270115")
        self.assertTrue(self.read(FakeFlex(statements=(xml,))), self.out.getvalue())
        self.assertTrue(self.costs_ledger.read_bytes().startswith(original))
        record, = [json.loads(x) for x in self.costs_ledger.read_bytes()[len(original):].splitlines()]
        self.assertEqual((record["id"], record["payload"]["amount"]), ("ibkr-flex:900000107:restated:1", -11))
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")

    def test_a_statement_ending_on_the_discarded_day_records_it_and_keeps_the_day_uncovered(self):
        original = self.hold_cost_restatement()
        summary = (b'        <CashTransaction accountId="DU0000001" currency="USD" type="Deposits/Withdrawals" '
                   b'dateTime="20270114" amount="2500" levelOfDetail="SUMMARY"/>\n')
        xml = self.statement(period=("20270112", "20270113")).replace(summary, b"")
        xml = xml.replace(b'amount="-10" transactionID', b'amount="-11" transactionID')
        self.assertNotIn(b'dateTime="20270114', xml, "no row outside the period")
        self.assertTrue(self.read_at(xml, date(2027, 1, 15)), self.out.getvalue())
        record, = [json.loads(x) for x in self.costs_ledger.read_bytes()[len(original):].splitlines()]
        self.assertEqual((record["id"], record["payload"]["amount"]), ("ibkr-flex:900000107:restated:1", -11))
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112",
                         "the statement's last day is always read again")
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270113", state="coverage-gap")

    def test_a_statement_reaching_the_held_day_without_the_row_advances_coverage(self):
        # A documented limit (ADR 0019, note of 2027-01-01): coverage checks the period, not the rows, so a
        # statement reaching the held day that omits the refused row is accepted. Pinned as today's behaviour.
        kept = self.engine_files()
        omitted = re.sub(rb'        <CashTransaction[^\n]*transactionID="900000107"[^\n]*\n', b"",
                         fixture("statement.xml"))
        for name, xml in (("omitted", omitted), ("repeated value", fixture("statement.xml"))):
            with self.subTest(name):
                self.reset(kept)
                self.hold_cost_restatement()
                held = self.costs_ledger.read_bytes()
                self.assertTrue(self.read_at(self.with_period(xml, "20270113", "20270116"), date(2027, 1, 17)),
                                self.out.getvalue())
                self.assertEqual(self.costs_ledger.read_bytes(), held, "nothing is written")
                latest = flex.read_costs(str(self.costs_ledger))
                self.assertEqual(latest["ibkr-flex:900000107"]["payload"]["amount"], -10.0, "the -10 keeps counting")
                self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270115")

    def test_a_padded_fee_refuses_the_statement_beside_a_late_deposit_in_all_three_steps(self):
        # A whole-statement refusal keeps cash coverage and writes no transfer (docs/manual/reconciliation.md,
        # "Amounts are kept exact"); costs and dividends hold before their own first discarded posting.
        kept = self.engine_files()
        deposit = (b'        <CashTransaction accountId="DU0000001" currency="USD" type="Deposits/Withdrawals" '
                   b'dateTime="20270112;120000" amount="100" transactionID="900000140" levelOfDetail="DETAIL"/>\n'
                   b'        <CashTransaction accountId="DU0000001" currency="USD" type="Dividends"')
        anchor = b'        <CashTransaction accountId="DU0000001" currency="USD" type="Dividends"'

        def statement(fee, dividend_day="20270113"):
            xml = fixture("statement.xml").replace(anchor, deposit, 1)
            xml = xml.replace(b'amount="-10" transactionID', 'amount="{}" transactionID'.format(fee).encode())
            return xml.replace(b'type="Dividends" dateTime="20270113"',
                               'type="Dividends" dateTime="{}"'.format(dividend_day).encode())

        def read(xml):
            return flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger),
                                  get=FakeFlex(statements=(xml,)), sleep=lambda s: None,
                                  now=lambda: datetime(2027, 1, 16, 2, 30, tzinfo=timezone.utc), err=self.out,
                                  dividends=True)

        dividends_file = self.dir / flex.DIVIDENDS_NAME
        with self.subTest("control: the unpadded fee records the deposit"):
            self.assertTrue(read(fixture("statement.xml")), self.out.getvalue())
            self.assertEqual(self.coverage()["covered_to"], "20270114")
            self.assertTrue(read(statement("-11")), self.out.getvalue())
            self.assertIn("ibkr-flex:900000140", [r["id"] for r in self.records()])
        for name, dividend_day, dividends_to in (("no dividend pending", "20270113", "20270114"),
                                                 ("a changed recorded dividend", "20270111", "20270110")):
            with self.subTest(name):
                self.reset(kept)
                self.assertTrue(read(fixture("statement.xml")), self.out.getvalue())
                cash = self.ledger.read_bytes()
                cash_coverage = Path(str(self.ledger) + flex.COVERAGE_SUFFIX).read_bytes()
                costs, dividends = self.costs_ledger.read_bytes(), dividends_file.read_bytes()
                self.assertFalse(read(statement("-11 ", dividend_day)))
                self.assertEqual(self.status()["state"], "set-aside")
                self.assertIn("900000107", self.status()["reason"])
                self.assertEqual(self.ledger.read_bytes(), cash, "no transfer is written")
                self.assertEqual(Path(str(self.ledger) + flex.COVERAGE_SUFFIX).read_bytes(), cash_coverage)
                self.assertEqual((self.costs_ledger.read_bytes(), dividends_file.read_bytes()), (costs, dividends))
                self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")
                self.assertEqual(self.coverage(dividends_file)["covered_to"], dividends_to)

    # A cost record whose transaction ID contains "restated" is one the engine's FlexCostID split can refuse, first
    # record or correction, so the reader refuses every new cost ID containing it before writing (ADR 0019, note
    # of 2027-01-01; docs/manual/reconciliation.md, "A transaction ID holding `:restated:`").
    def test_a_cost_id_holding_restated_is_refused_before_writing(self):
        kept = self.engine_files()

        def read(xml):
            return flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger),
                                  get=FakeFlex(statements=(xml,)), sleep=lambda s: None,
                                  now=lambda: datetime(2027, 1, 16, 2, 30, tzinfo=timezone.utc), err=self.out,
                                  dividends=True)

        def seeded(ident):
            """Costs read through Jan 14, with a first record of ident (-2 on Jan 13) already in the ledger."""
            self.assertTrue(read(fixture("statement.xml")), self.out.getvalue())
            if ident is not None:
                with open(self.costs_ledger, "a") as ledger:
                    ledger.write(flex._line({
                        "id": "ibkr-flex:" + ident, "type": "account.cost", "schema_version": 1,
                        "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
                        "payload": {"kind": "fee", "amount": -2.0, "currency": "USD",
                                    "as_of": "2027-01-13T05:00:00Z", "transaction_id": ident}}))
            self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")

        def assert_refused(xml, ident):
            before = self.costs_ledger.read_bytes()
            self.assertFalse(read(xml))
            status = self.costs_status()
            self.assertEqual(status["state"], "set-aside")
            self.assertIn(ident, status["reason"])
            self.assertIn("transaction ID contains 'restated'", status["reason"])
            self.assertEqual(self.costs_ledger.read_bytes(), before, "nothing is written")
            self.assertEqual(self.status()["state"], "read", "cash proceeds")
            self.assertEqual(json.loads(Path(str(self.dir / flex.DIVIDENDS_NAME) + flex.STATUS_SUFFIX)
                                        .read_text())["state"], "read", "dividends proceed")
            self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")
            self.assertFalse(read(self.empty_statement("20270114", "20270116")))
            self.assertEqual(self.costs_status()["state"], "coverage-gap")
            self.assertIn("reach back to 20270113", self.costs_status()["reason"])

        for name, ident, amount in (("a new restated:7", "restated:7", "-2"), ("a new bare restated", "restated", "-2"),
                                    ("a new T:restated", "900000120:restated", "-2"),
                                    ("a new unrestated", "unrestated", "-2"),
                                    ("a new zero restated:7", "restated:7", "0"),
                                    ("zero-cost-mark", "900000120:restated:1", "0")):
            with self.subTest(name):
                self.reset(kept)
                seeded(None)
                assert_refused(self.statement((ident, "20270113", amount, "USD", "Other Fees")), ident)
        for ident in ("restated", "900000120:restated"):
            with self.subTest("an unchanged recorded {} line still reads".format(ident)):
                self.reset(kept)
                seeded(ident)
                before = self.costs_ledger.read_bytes()
                self.assertIn("ibkr-flex:" + ident, flex.read_costs(str(self.costs_ledger)))
                self.assertTrue(read(self.statement((ident, "20270113", "-2", "USD", "Other Fees"))),
                                self.out.getvalue())
                self.assertEqual(self.costs_status()["state"], "read")
                self.assertEqual(self.costs_ledger.read_bytes(), before)
            with self.subTest("a restatement of a recorded {} line".format(ident)):
                assert_refused(self.statement((ident, "20270113", "-3", "USD", "Other Fees")), ident)

    def test_a_late_cost_discarded_with_a_refusal_must_be_reread(self):
        self.assertTrue(self.read(FakeFlex()))
        xml = self.statement(("900000120", "20270112", "-2", "USD", "Other Fees"))
        self.assert_costs_set_aside(xml.replace(b'amount="-10"', b'amount="1e-400"'), "900000107")
        self.assert_costs_set_aside(self.empty_statement("20270113", "20270116"), "20270112", state="coverage-gap")
        self.assertTrue(self.read(FakeFlex(statements=(xml,))))
        self.assertEqual(self.costs()[-1]["id"], "ibkr-flex:900000120")

    def test_a_failed_coverage_write_reports_both_the_refused_cost_and_the_write_failure(self):
        self.assertTrue(self.read(FakeFlex()))
        path = str(self.costs_ledger) + flex.COVERAGE_SUFFIX
        Path(path + ".tmp").mkdir()
        self.assert_costs_set_aside(self.restated_statement("1e-400"), "900000107", "exactly", "coverage")
        Path(path + ".tmp").rmdir()
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270112", state="coverage-gap")
        self.assertIsNone(self.coverage(self.costs_ledger))

    def assert_cost_coverage_removal_refused(self, failure):
        with unittest.mock.patch.object(flex, "_set_aside", wraps=flex._set_aside) as set_aside:
            self.assert_costs_set_aside(self.restated_statement("1e-400"), "900000107", "exactly",
                                        "could not save coverage before 20270113",
                                        "could not durably remove stale coverage", failure)
        self.assertIsInstance(set_aside.call_args.args[0], flex.StatementRefused)

    def test_a_failed_unlink_after_a_failed_coverage_write_sets_costs_aside(self):
        self.assertTrue(self.read(FakeFlex()))
        path = str(self.costs_ledger) + flex.COVERAGE_SUFFIX
        Path(path + ".tmp").mkdir()
        unlink = flex.os.unlink

        def fail_coverage_unlink(target):
            if target == path:
                raise OSError("unlink failed")
            unlink(target)

        with unittest.mock.patch.object(flex.os, "unlink", fail_coverage_unlink):
            self.assert_cost_coverage_removal_refused("unlink failed")

    def test_a_failed_directory_sync_after_removing_stale_coverage_sets_costs_aside(self):
        self.assertTrue(self.read(FakeFlex()))
        path = str(self.costs_ledger) + flex.COVERAGE_SUFFIX
        Path(path + ".tmp").mkdir()
        sync = flex._sync_directory
        failed = False

        synced = []

        def fail_after_unlink(directory):
            nonlocal failed
            if not failed and not Path(path).exists():
                failed = True
                synced.append(directory)
                raise OSError("directory sync failed")
            sync(directory)

        with unittest.mock.patch.object(flex, "_sync_directory", fail_after_unlink):
            self.assert_cost_coverage_removal_refused("directory sync failed")
        self.assertEqual(synced, [os.path.dirname(os.path.abspath(path))],
                         "the ledger's own folder is synced right after the coverage is removed")
        self.assertIsNone(self.coverage(self.costs_ledger))

    def test_a_refused_restatement_on_the_minimum_day_cannot_keep_prior_coverage(self):
        self.assertTrue(self.read(FakeFlex()))
        original = self.costs_ledger.read_bytes()
        xml = self.restated_statement("1e-400").replace(b'20270113" amount="1e-400"', b'00010101" amount="1e-400"')
        self.assert_costs_set_aside(xml, "900000107", "00010101", "coverage")
        self.assertIsNone(self.coverage(self.costs_ledger))
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270112", state="coverage-gap")
        # With no bound left, the approval day suffices even though the restatement predates it (ADR 0019).
        self.assertTrue(self.read(FakeFlex(statements=(self.empty_statement("20270112", "20270115"),))))
        self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270114")
        self.assertEqual(self.costs_ledger.read_bytes(), original)

    def test_a_new_cost_the_ledger_cannot_hold_exactly_sets_the_costs_aside_writing_nothing(self):
        for amount in self.INEXACT_AMOUNTS:
            with self.subTest(amount):
                statement = fixture("statement.xml").replace(b'amount="-10" transactionID',
                                                             'amount="{}" transactionID'.format(amount).encode())
                self.assert_costs_set_aside(statement, "900000107", str(Decimal(amount)), "exactly")
                self.assertFalse(self.costs_ledger.exists(), "no cost of the statement is written")
                self.assertIsNone(self.coverage(self.costs_ledger))

    def test_a_cost_restated_to_an_amount_the_ledger_cannot_hold_exactly_sets_the_costs_aside(self):
        self.read(FakeFlex())
        for amount in self.INEXACT_AMOUNTS:
            with self.subTest(amount):
                self.assert_costs_set_aside(self.restated_statement(amount), "900000107", str(Decimal(amount)),
                                            "exactly", "recorded: fee -10.0 USD")
        self.assertTrue(self.read(FakeFlex()), "the ledger is still one both readers accept")

    def test_a_cost_restated_from_1_005_to_1_0049999999999999_is_never_read_as_unchanged(self):
        self.read(FakeFlex())
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement("-1.005"),))))
        self.assertEqual(self.costs_status()["restated"], 1)
        self.assert_costs_set_aside(self.restated_statement("-1.0049999999999999"), "900000107",
                                    "-1.0049999999999999", "recorded: fee -1.005 USD")
        self.assertNotIn(", now ", self.costs_status()["reason"], "never the rounded figure as IBKR's")
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement("-1.0050"),))),
                        "the same value in other digits is unchanged")
        self.assertEqual(self.costs_status().get("restated", 0), 0)

    def test_a_bad_cost_amount_refuses_the_statement_and_holds_coverage_across_readings(self):
        for field in (b'amount="NaN"', b'amount="_0_"', b'amount="lots"', b''):
            with self.subTest(field=field):
                self.assertTrue(self.read(FakeFlex()))
                before = self.costs_ledger.read_bytes()
                self.assert_set_aside(self.restated_statement().replace(b'amount="-11"', field), "900000107")
                self.assertEqual(self.costs_ledger.read_bytes(), before)
                self.assertEqual(self.coverage(self.costs_ledger)["covered_to"], "20270112")
                self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270113",
                                            state="coverage-gap")

    def test_a_cost_without_a_posting_day_requires_a_first_reading_again(self):
        self.assertTrue(self.read(FakeFlex()))
        xml = self.restated_statement().replace(b'dateTime="20270113" amount="-11"', b'amount="-11"')
        self.assert_set_aside(xml, "900000107")
        self.assertIsNone(self.coverage(self.costs_ledger))
        self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270112", state="coverage-gap")

    def test_a_cost_whose_posting_day_cannot_be_read_requires_a_first_reading_again(self):
        # Fail closed: a dateTime that is present but not a date removes the coverage, as a missing one does.
        for when in (b"2027-01-13", b"20271313", b"20270113;250000"):
            with self.subTest(when=when):
                self.setUp()
                self.assertTrue(self.read(FakeFlex()))
                xml = self.restated_statement().replace(b'dateTime="20270113" amount="-11"',
                                                        b'dateTime="' + when + b'" amount="-11"')
                self.assert_set_aside(xml, "900000107")
                self.assertIsNone(self.coverage(self.costs_ledger))
                self.assert_costs_set_aside(self.empty_statement("20270114", "20270116"), "20270112",
                                            state="coverage-gap")

    def test_an_unrepresentable_time_after_a_bad_amount_still_refuses_the_statement(self):
        self.assertTrue(self.read(FakeFlex()))
        xml = self.statement(("900000120", "20270113", "NaN", "USD", "Other Fees"),
                             ("900000121", "99991231;230000", "-2", "USD", "Other Fees"))
        self.assert_set_aside(xml, "900000120")
        self.assertIsNone(self.coverage(self.costs_ledger))

    def test_a_cost_amount_that_is_not_finite_refuses_the_statement(self):
        for amount in ("NaN", "-Infinity", "sNaN"):
            with self.subTest(amount):
                statement = fixture("statement.xml").replace(b'amount="-10" transactionID',
                                                             'amount="{}" transactionID'.format(amount).encode())
                with self.assertRaisesRegex(flex.StatementRefused, "900000107.*not (finite|a number)"):
                    flex.parse_statement(statement, ACCOUNT)

    def test_inexact_interest_is_never_appended_to(self):
        costs = fixture("costs.jsonl").decode()
        self.costs_ledger.write_text(costs.replace('"amount":0.75', '"amount":0.75000000000000001'))
        self.assert_costs_set_aside(fixture("statement.xml"), "line 4 is not a cost")

    def test_a_field_written_twice_in_the_costs_ledger_sets_the_costs_aside_and_is_never_appended_to(self):
        self.read(FakeFlex())
        good = self.costs_ledger.read_text()
        lines = good.splitlines()
        later = self.restated_statement()
        for name, line in damaged_lines(lines[3], '"amount":-10.0', "-5.0"):
            with self.subTest(name):
                self.costs_ledger.write_text("\n".join(lines[:3] + [line]) + "\n")
                self.assert_costs_set_aside(later, "line 4 is not a cost")
        self.costs_ledger.write_text(good)
        self.assertTrue(self.read(FakeFlex(statements=(later,))), "put back, it is read and appended to again")

    def test_a_note_written_twice_in_the_costs_ledger_sets_the_costs_aside(self):
        self.read(FakeFlex())
        self.assertTrue(self.read(FakeFlex(statements=(self.restated_statement(),))))
        text = self.costs_ledger.read_text()
        self.assertEqual(text.count('"note":'), 1)
        self.costs_ledger.write_text(text.replace('"note":', '"note":"restated: was x","note":'))
        self.assert_costs_set_aside(self.restated_statement(), "line 5 is not a cost")

    def test_a_cost_whose_id_reads_as_a_restatement_sets_the_costs_aside_and_the_transfers_are_still_written(self):
        for ident in ("900000107:restated:1", "900000107:restated:x", ":restated:"):
            with self.subTest(ident):
                statement = fixture("statement.xml").replace(b'transactionID="900000107"',
                                                             'transactionID="{}"'.format(ident).encode())
                self.assert_costs_set_aside(statement, ident, "not a cost this reader can write", "restatement")
                self.assertFalse(self.costs_ledger.exists(), "no cost of the statement is written")
                self.assertEqual(len(self.records()), 2)

    def test_a_costs_line_whose_transaction_id_reads_as_a_restatement_is_never_appended_to(self):
        self.read(FakeFlex())
        self.costs_ledger.write_text(self.costs_ledger.read_text().replace("900000107", "900000107:restated:1"))
        self.assert_costs_set_aside(fixture("statement.xml"), "line 4 is not a cost")

    def test_a_restatement_line_not_as_the_reader_writes_it_sets_the_costs_aside(self):
        self.read(FakeFlex())
        good = self.costs_ledger.read_text()
        restated = json.loads(good.splitlines()[3])
        restated["id"] += ":restated:1"
        restated["note"] = "restated: was fee -10.0 USD on 2027-01-13T05:00:00Z, now fee -10.0 USD on 2027-01-13T05:00:00Z"
        for name, change in (("a second restatement numbered 1", lambda r: r),
                             ("a note that is not a restatement", lambda r: dict(r, note="edited")),
                             ("a restatement of a cost never recorded",
                              lambda r: dict(r, id="ibkr-flex:900000199:restated:1",
                                             payload=dict(r["payload"], transaction_id="900000199")))):
            with self.subTest(name):
                lines = [restated, change(dict(restated))] if name.startswith("a second") else [change(dict(restated))]
                self.costs_ledger.write_text(good + "".join(json.dumps(r) + "\n" for r in lines))
                self.assert_costs_set_aside(fixture("statement.xml"), "not a cost as this reader writes it")

    def test_an_unwritable_costs_status_never_stops_the_transfers_being_recorded(self):
        Path(str(self.costs_ledger) + flex.STATUS_SUFFIX).mkdir()
        self.assertFalse(self.read(FakeFlex()), "the costs not recorded fail the unit")
        self.assertEqual(self.status()["state"], "read")
        self.assertEqual([r["id"] for r in self.records()], ["ibkr-flex:900000101", "ibkr-flex:900000102"])
        self.assertIn("costs", self.out.getvalue())

    def test_a_torn_costs_line_sets_aside_only_the_costs_and_the_transfers_are_still_written(self):
        self.costs_ledger.write_text('{"id": "something else"}\n')
        self.assert_costs_set_aside(fixture("statement.xml"), "costs")
        self.assertEqual([r["id"] for r in self.records()], ["ibkr-flex:900000101", "ibkr-flex:900000102"])

    def test_a_costs_ledger_not_utf8_sets_aside_only_the_costs_with_its_reason(self):
        self.costs_ledger.write_bytes(b"\xff\xfe\n")
        self.assert_costs_set_aside(fixture("statement.xml"), "UTF-8")

    def test_the_costs_status_says_running_once_the_cash_ledger_is_final(self):
        # A costs step stopped part way leaves "running" in the costs status, never the previous "read"; it is
        # written only after the cash ledger and its period, so it can never stop them. The cash status still says
        # "running" then: it says "read" only once the costs are written, so the engine, which reads the status
        # before both ledgers, never takes a day as covered whose costs it has not been given (ADR 0019, amended
        # 2026-12-04).
        self.read(FakeFlex())
        seen = []
        read_costs = flex.read_costs

        def spy(path):
            seen.append((self.costs_status(), self.status()))
            return read_costs(path)
        with unittest.mock.patch.object(flex, "read_costs", spy):
            self.read(FakeFlex(), now=datetime(2027, 1, 17, 2, 30, tzinfo=timezone.utc))
        costs, cash = seen[0]
        self.assertEqual((costs["state"], costs["checked_at"]), ("running", "2027-01-17T02:30:00Z"))
        self.assertEqual((cash["state"], cash["checked_at"]), ("running", "2027-01-17T02:30:00Z"))
        self.assertEqual((self.costs_status()["state"], self.status()["state"]), ("read", "read"))

    def test_a_reading_set_aside_before_its_statement_sets_aside_the_costs_too(self):
        self.assertFalse(self.read(FakeFlex(send="send_expired.xml")))
        self.assertEqual(self.costs_status()["state"], "set-aside")
        self.assertIn("no statement", self.costs_status()["reason"])

    def test_costs_first_read_after_cash_coverage_must_reach_back_to_the_approval_day(self):
        # An installation whose cash ledger was read before the costs were: the costs keep their own period, so
        # their first reading must reach back to the first run's approval day as the cash ledger's first did.
        Path(str(self.ledger) + flex.COVERAGE_SUFFIX).write_text(
            json.dumps({"from_date": "20270112", "covered_to": "20270114"}) + "\n")
        status = self.assert_costs_set_aside(self.statement(period=("20270115", "20270118")), "20270112",
                                             state="coverage-gap")
        self.assertNotIn("covered_to", status)
        self.assertFalse(self.costs_ledger.exists())

    def test_a_cost_dated_before_the_first_runs_approval_day_is_not_written(self):
        xml = fixture("statement.xml").replace(b'dateTime="20270113" amount="-3.21"',
                                               b'dateTime="20270111" amount="-3.21"')
        self.assertTrue(self.read(FakeFlex(statements=(xml,))))
        self.assertNotIn("ibkr-flex:900000104", [r["id"] for r in self.costs()])
        self.assertEqual(len(self.costs()), 3)

    def test_a_cost_of_nothing_is_not_written(self):
        xml = fixture("statement.xml").replace(b'amount="-10" transactionID', b'amount="0" transactionID')
        self.assertTrue(self.read(FakeFlex(statements=(xml,))))
        self.assertEqual(len(self.costs()), 3)

    def test_a_costs_ledger_not_as_the_reader_writes_it_is_never_appended_to(self):
        self.costs_ledger.write_text('{"id": "something else"}\n')
        self.assert_costs_set_aside(fixture("statement.xml"), "costs")
        self.assertEqual(self.costs_ledger.read_text(), '{"id": "something else"}\n')

    def test_a_torn_costs_ledger_is_never_appended_to(self):
        self.read(FakeFlex())
        self.costs_ledger.write_bytes(self.costs_ledger.read_bytes()[:-5])
        self.assert_costs_set_aside(fixture("statement.xml"), "whole line")

    def test_a_cost_ledger_value_not_as_the_reader_writes_it_sets_the_costs_aside(self):
        self.read(FakeFlex())
        good = self.costs_ledger.read_text().splitlines()
        for field, value in (("amount", "1"), ("amount", 0), ("kind", "dividend"), ("currency", "usd")):
            with self.subTest(field=field, value=value):
                record = json.loads(good[1])
                record["payload"][field] = value
                self.costs_ledger.write_text(good[0] + "\n" + json.dumps(record) + "\n")
                self.assert_costs_set_aside(fixture("statement.xml"), "line 2")

    def test_a_year_before_1000_is_written_with_four_digits_on_every_platform(self):
        # Linux's strftime before Python 3.13 writes %Y unpadded, a form the engine refuses (internal/event
        # parseFlexStamp, which accepts both times here).
        for moment, text in ((datetime(1, 1, 1, 0, 0, 1, tzinfo=timezone.utc), "0001-01-01T00:00:01Z"),
                             (datetime(999, 6, 1, tzinfo=timezone.utc), "0999-06-01T00:00:00Z")):
            with self.subTest(text):
                self.assertEqual(flex._stamp(moment), text)
                self.assertTrue(flex._stamp_as_written(text))

    def test_a_costs_line_at_the_first_second_of_the_year_1_is_never_appended_to(self):
        # Go's zero time, which the engine's decoder refuses (internal/event parseFlexStamp).
        self.read(FakeFlex())
        good = self.costs_ledger.read_text().splitlines()[0]
        self.assertEqual(good.count("2027-01-13T05:00:00Z"), 2)
        self.costs_ledger.write_text(good.replace("2027-01-13T05:00:00Z", "0001-01-01T00:00:00Z") + "\n")
        self.assert_costs_set_aside(fixture("statement.xml"), "line 1")

    def test_every_form_of_costs_line_is_byte_for_byte_the_one_the_engines_decoder_is_tested_on(self):
        # internal/event TestTheCostsLedgerTheReaderWritesIsRead and internal/report
        # TestEveryCostsLineTheFlexReaderWritesIsRead decode the same file, so the two sides cannot drift.
        def posting(n, kind, amount):
            return flex.Posting(str(900000500 + n), kind, "", datetime(2027, 1, 14, 5, n, tzinfo=timezone.utc),
                                Decimal(amount), "USD", False)

        lines = [flex._line(flex._cost_record(posting(n, kind, amount))) for n, (kind, amount) in enumerate(
            zip(flex.COST_KINDS, ("-1.25", "-10", "-3.5", "0.75"), strict=True), 1)]
        # A cost restated, then reversed: each restatement follows the latest record as read back.
        for amount in ("-11.5", "0"):
            self.costs_ledger.write_text("".join(lines))
            latest = flex.read_costs(self.costs_ledger)["ibkr-flex:900000502"]
            lines.append(flex._line(flex._cost_record(posting(2, "fee", amount), restates=latest)))
        self.costs_ledger.write_text("".join(lines))
        self.assertEqual(self.costs_ledger.read_bytes(), fixture("costs.jsonl"))
        self.assertEqual(flex.read_costs(self.costs_ledger)["ibkr-flex:900000502"]["restatements"], 2)

    def test_the_cost_status_file_says_how_far_the_costs_are_recorded(self):
        self.read(FakeFlex())
        status = json.loads(Path(str(self.costs_ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertEqual((status["state"], status["covered_to"]), ("read", "20270114"))

    def test_a_reading_after_a_set_aside_clears_it(self):
        self.read(FakeFlex(send="send_expired.xml"))
        self.assertTrue(self.read(FakeFlex()))
        self.assertEqual(self.status()["state"], "read")


def with_trades(xml, *rows):
    """An Activity statement with a Trades section of rows, each (ID, dateTime[, levelOfDetail[, account]])."""
    lines = "".join('        <Trade accountId="{}" symbol="SPY" quantity="4" tradePrice="400.5" dateTime="{}" '
                    'tradeID="{}" levelOfDetail="{}"/>\n'.format(row[3] if len(row) > 3 else ACCOUNT, row[1], row[0],
                                                                row[2] if len(row) > 2 else "EXECUTION")
                    for row in rows)
    return xml.replace(b"      </CashTransactions>\n",
                       b"      </CashTransactions>\n      <Trades>\n" + lines.encode() + b"      </Trades>\n")


def confirms(*rows, extra=b""):
    """trade_confirms.xml with its rows replaced by rows, each (ID, dateTime[, levelOfDetail[, account]]), and extra
    (raw XML) added inside the TradeConfirms section."""
    xml = fixture("trade_confirms.xml")
    start, end = xml.index(b"        <TradeConfirm "), xml.index(b"      </TradeConfirms>")
    lines = "".join('        <TradeConfirm accountId="{}" symbol="SPY" quantity="4" tradePrice="400.5" dateTime="{}" '
                    'tradeID="{}" levelOfDetail="{}"/>\n'.format(row[3] if len(row) > 3 else ACCOUNT, row[1], row[0],
                                                                row[2] if len(row) > 2 else "EXECUTION")
                    for row in rows)
    return xml[:start] + lines.encode() + extra + xml[end:]


class ExecutionsTests(ReadOnceHarness):
    """The executions proof (ADR 0019, amended 2026-10-27): every execution IBKR's Trade Confirmation statement lists
    for the account, and the moment up to which it lists them all, kept beside the ledger for the adapter's morning
    reading."""

    # 05:30 New York on the statement's last day, before the data job's first firing.
    MORNING = datetime(2027, 1, 15, 10, 30, tzinfo=timezone.utc)

    def proof(self):
        return json.loads(Path(flex.executions_path(str(self.ledger))).read_text())

    def read_trades(self, *trades, now=MORNING, trades_query="654321", service=None):
        """A reading of the cash query, then the trades query answered by trades (fixture names or bytes)."""
        service = service or FakeFlex(statements=("statement.xml",) + (trades or ("trade_confirms.xml",)))
        return flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger), get=service,
                              sleep=lambda s: None, now=lambda: now, err=self.out, trades_query_id=trades_query)

    def assert_proof_set_aside(self, *said):
        proof = self.proof()
        self.assertEqual(proof["state"], "set-aside")
        for text in said:
            self.assertIn(text, proof["reason"])
        self.assertNotIn(TOKEN, json.dumps(proof))
        return proof

    def test_a_trades_query_is_read_beside_the_cash_query(self):
        service = FakeFlex(statements=("statement.xml", "trade_confirms.xml"))
        self.assertTrue(self.read_trades(service=service), self.out.getvalue())
        asked = [params.get("q") for url, params in service.calls if url == flex.SEND_REQUEST_URL]
        self.assertEqual(asked, [QUERY, "654321"])
        proof = self.proof()
        self.assertEqual((proof["state"], proof["query"], proof["section"], proof["from_date"], proof["to_date"]),
                         ("read", "trades", "TradeConfirms", "20270108", "20270115"))
        self.assertEqual(proof["account_id"], ACCOUNT, "the account the statement was checked against")
        self.assertEqual(proof["fetched_at"], "2027-01-15T10:30:00Z")
        # A statement lists every execution only up to the start of its last day (an execution late in an
        # evening can carry the next day's trade date), and no later than an hour before it was asked for.
        self.assertEqual(proof["covered_until"], "2027-01-15T05:00:00Z")
        self.assertEqual(proof["executions"], [{"id": "0001f4e8.0001.01.01", "at": "2027-01-14T15:15:00Z"},
                                               {"id": "700000201", "at": "2027-01-14T15:15:00Z"}],
                         "every row counts, an order's row too: a proof can only be stricter for it")
        self.assertEqual(len(self.records()), 2, "the cash ledger is written as before")

    def test_the_trades_query_is_asked_for_the_last_seven_days_and_the_cash_query_for_its_own_period(self):
        # The portal fixes a Trade Confirmation query's period at Today, so the reader asks for the 7 New York
        # calendar days before its own day through that day (Flex Web Service v3 SendRequest fd and td).
        service = FakeFlex(statements=("statement.xml", "trade_confirms.xml"))
        self.assertTrue(self.read_trades(service=service), self.out.getvalue())
        sent = [params for url, params in service.calls if url == flex.SEND_REQUEST_URL]
        self.assertEqual([(p.get("q"), p.get("fd"), p.get("td")) for p in sent],
                         [(QUERY, None, None), ("654321", "20270108", "20270115")])

    def test_a_statement_that_ignored_the_requested_dates_is_set_aside(self):
        # IBKR answering with the query's saved period (Today) instead of the dates asked for.
        today = fixture("trade_confirms.xml").replace(b'fromDate="20270108"', b'fromDate="20270115"')
        self.assertFalse(self.read_trades(today))
        self.assert_proof_set_aside("IBKR ignored the requested dates", "20270108", "20270115")

    def test_a_statement_ending_before_the_requested_day_is_set_aside(self):
        early = fixture("trade_confirms.xml").replace(b'toDate="20270115"', b'toDate="20270114"')
        self.assertFalse(self.read_trades(early))
        self.assert_proof_set_aside("IBKR ignored the requested dates")

    def test_a_requested_start_on_a_holiday_may_begin_at_the_next_session(self):
        # Monday 2027-01-25: seven days before is Martin Luther King Jr. Day; a statement from the session after it
        # still covers every day the request does that held a session.
        monday = datetime(2027, 1, 25, 10, 30, tzinfo=timezone.utc)
        xml = fixture("trade_confirms.xml").replace(b'fromDate="20270108" toDate="20270115"',
                                                    b'fromDate="20270119" toDate="20270125"')
        cash = self.statement(("900000101", "20270114", "2500"), period=("20261226", "20270124"))
        self.assertTrue(self.read_trades(now=monday, service=FakeFlex(statements=(cash, xml))), self.out.getvalue())
        self.assertEqual(self.proof()["from_date"], "20270119")

    def test_a_holiday_reading_ending_on_the_session_before_covers_only_to_that_sessions_start(self):
        # Monday 2027-01-18 (Martin Luther King Jr. Day): td is the holiday and IBKR's statement ends on Friday, the
        # session before. That is the period asked for (no session in between), so the proof is read, but it lists
        # every execution only up to the start of Friday: Friday's evening is not proven.
        holiday = datetime(2027, 1, 18, 10, 30, tzinfo=timezone.utc)
        xml = fixture("trade_confirms.xml").replace(b'fromDate="20270108" toDate="20270115"',
                                                    b'fromDate="20270111" toDate="20270115"')
        cash = self.statement(("900000101", "20270114", "2500"), period=("20261219", "20270117"))
        self.assertTrue(self.read_trades(now=holiday, service=FakeFlex(statements=(cash, xml))), self.out.getvalue())
        proof = self.proof()
        self.assertEqual((proof["state"], proof["to_date"], proof["covered_until"]),
                         ("read", "20270115", "2027-01-15T05:00:00Z"))

    def test_the_trades_query_waits_after_the_cash_query_and_both_keep_ibkrs_rate(self):
        clock = FakeClock()
        service = TimedFlex(clock, statements=("statement.xml", "trade_confirms.xml"))
        self.assertTrue(flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger), get=service,
                                       sleep=clock.sleep, monotonic=clock, now=lambda: self.MORNING, err=self.out,
                                       trades_query_id="654321"), self.out.getvalue())
        sends = [n for n, (url, _) in enumerate(service.calls) if url == flex.SEND_REQUEST_URL]
        self.assertGreaterEqual(service.times[sends[1]] - service.times[sends[1] - 1], flex.QUERY_GAP)
        assert_within_rate(self, service.times)

    def test_too_many_requests_is_retried_after_10_30_and_60_seconds(self):
        # IBKR's error 1018 ("Too many requests have been made from this token"): wait and ask again.
        clock = FakeClock()
        service = TimedFlex(clock, sends=["send_ok.xml", "send_too_many.xml", "send_too_many.xml", "send_ok.xml"],
                            statements=("statement.xml", "trade_confirms.xml"))
        self.assertTrue(flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger), get=service,
                                       sleep=clock.sleep, monotonic=clock, now=lambda: self.MORNING, err=self.out,
                                       trades_query_id="654321"), self.out.getvalue())
        self.assertEqual(self.proof()["state"], "read")
        backoffs = [s for s in clock.slept if s in flex.RATE_BACKOFF]
        self.assertEqual(backoffs, [10, 30])
        assert_within_rate(self, service.times)

    def test_too_many_requests_after_every_backoff_sets_the_proof_aside(self):
        clock = FakeClock()
        service = TimedFlex(clock, sends=["send_ok.xml"] + ["send_too_many.xml"] * 4,
                            statements=("statement.xml",))
        self.assertFalse(flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger), get=service,
                                        sleep=clock.sleep, monotonic=clock, now=lambda: self.MORNING, err=self.out,
                                        trades_query_id="654321"))
        self.assert_proof_set_aside("1018")
        self.assertEqual([s for s in clock.slept if s in flex.RATE_BACKOFF], [10, 30, 60])
        self.assertEqual(len(self.records()), 2, "the cash ledger is still written")

    def test_too_many_requests_while_polling_is_retried_too(self):
        clock = FakeClock()
        service = TimedFlex(clock, statements=("send_too_many.xml", "statement.xml"))
        self.assertEqual(flex.fetch_statement(TOKEN, QUERY, get=service, sleep=clock.sleep, monotonic=clock),
                         fixture("statement.xml"))
        self.assertIn(10, clock.slept)

    def test_a_holiday_reading_ending_a_session_earlier_than_the_session_before_is_set_aside(self):
        # Monday 2027-01-18 (a holiday): td's last session is Friday 2027-01-15; a statement ending Thursday
        # 2027-01-14 leaves Friday out, so IBKR ignored the dates asked for.
        holiday = datetime(2027, 1, 18, 10, 30, tzinfo=timezone.utc)
        xml = fixture("trade_confirms.xml").replace(b'fromDate="20270108" toDate="20270115"',
                                                    b'fromDate="20270111" toDate="20270114"')
        cash = self.statement(("900000101", "20270114", "2500"), period=("20261219", "20270117"))
        self.assertFalse(self.read_trades(now=holiday, service=FakeFlex(statements=(cash, xml))))
        self.assert_proof_set_aside("IBKR ignored the requested dates", "20270111", "20270118", "20270114")

    def instance(self, name):
        """A second account's ledger folder beside this one, under the same Flex state root."""
        folder = self.dir / "root" / name
        folder.mkdir(parents=True)
        return folder / "cash-movements.jsonl"

    def test_two_readers_sharing_the_token_keep_ibkrs_rate_together(self):
        # Every account's reader takes the server's one turn: one holds it for its whole reading, and the next
        # starts its requests only once a minute has passed since the last one, so the two streams together keep
        # 1 request a second and 10 a minute.
        clock = FakeClock()
        times = []
        for name in ("boost", "trad-ira"):
            ledger = self.instance(name)
            service = TimedFlex(clock, statements=("statement.xml", "trade_confirms.xml"))
            service.times = times
            self.assertTrue(flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(ledger), get=service,
                                           sleep=clock.sleep, monotonic=clock, now=lambda: self.MORNING,
                                           err=self.out, trades_query_id="654321"), self.out.getvalue())
        self.assertEqual(len(times), 8)
        assert_within_rate(self, times)

    def test_a_reader_waits_for_the_token_then_sets_itself_aside(self):
        ledger = self.instance("roth-ira")
        root = os.open(str(ledger.parent.parent), os.O_RDONLY)
        self.addCleanup(os.close, root)
        fcntl.flock(root, fcntl.LOCK_EX)  # another account's reader holds the token
        clock = FakeClock()
        service = TimedFlex(clock, statements=("statement.xml", "trade_confirms.xml"))
        self.assertFalse(flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(ledger), get=service,
                                        sleep=clock.sleep, monotonic=clock, now=lambda: self.MORNING, err=self.out,
                                        trades_query_id="654321"))
        self.assertEqual(service.calls, [], "nothing is asked of IBKR without the token")
        self.assertGreaterEqual(sum(clock.slept), flex.TOKEN_LOCK_WAIT)
        status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertEqual(status["state"], "set-aside")
        self.assertIn("another Flex reader", status["reason"])
        proof = json.loads(Path(flex.executions_path(str(ledger))).read_text())
        self.assertEqual(proof["state"], "set-aside")
        self.assertIn("another Flex reader", proof["reason"])

    def read_instance(self, ledger, clock, service, **kwargs):
        return flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(ledger), get=service, sleep=clock.sleep,
                              monotonic=clock, now=kwargs.pop("now", lambda: self.MORNING), err=self.out,
                              trades_query_id="654321", **kwargs)

    def test_the_first_request_comes_a_full_minute_after_the_token_is_taken(self):
        # The holder before may have been killed straight after a request, leaving no cooldown of its own: every
        # reader waits TOKEN_COOLDOWN on the steady clock once it holds the token, whatever came before.
        ledger = self.instance("boost")
        clock = FakeClock()
        start = clock()
        service = TimedFlex(clock, statements=("statement.xml", "trade_confirms.xml"))
        self.assertTrue(self.read_instance(ledger, clock, service), self.out.getvalue())
        self.assertGreaterEqual(service.times[0] - start, flex.TOKEN_COOLDOWN)
        self.assertEqual(clock.slept[0], flex.TOKEN_COOLDOWN)
        self.assertFalse(any(p.name == "token-last-request.json" for p in ledger.parent.parent.rglob("*")),
                         "no request record is kept")

    def test_a_root_that_cannot_be_opened_is_set_aside_at_once_with_its_error(self):
        ledger = self.instance("roth-ira")
        clock = FakeClock()
        service = TimedFlex(clock, statements=("statement.xml",))
        with unittest.mock.patch.object(flex, "_open_root", side_effect=PermissionError(13, "Permission denied")):
            self.assertFalse(self.read_instance(ledger, clock, service))
        self.assertLess(sum(clock.slept), flex.TOKEN_LOCK_POLL)
        status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertIn("Permission denied", status["reason"])
        self.assertNotIn("another Flex reader", status["reason"])
        self.assertEqual(service.calls, [])

    def test_the_token_is_released_when_a_reading_fails_with_an_error(self):
        ledger = self.instance("boost")
        clock = FakeClock()

        def broken(url, params):
            raise RuntimeError("a defect")
        with self.assertRaises(RuntimeError):
            self.read_instance(ledger, clock, broken)
        root = os.open(str(ledger.parent.parent), os.O_RDONLY)
        self.addCleanup(os.close, root)
        fcntl.flock(root, fcntl.LOCK_EX | fcntl.LOCK_NB)  # raises if the lock was left held
        fcntl.flock(root, fcntl.LOCK_UN)

    def test_a_token_wait_that_times_out_says_only_that(self):
        ledger = self.instance("roth-ira")
        root = os.open(str(ledger.parent.parent), os.O_RDONLY)
        self.addCleanup(os.close, root)
        fcntl.flock(root, fcntl.LOCK_EX)
        clock = FakeClock()
        self.assertFalse(self.read_instance(ledger, clock, TimedFlex(clock)))
        said = self.out.getvalue()
        self.assertIn("another Flex reader", said)
        self.assertNotIn("no Trade Confirmation query is named", said)

    def test_a_proof_never_reaches_past_an_hour_before_it_was_asked_for(self):
        # IBKR: a new execution is typically in a newly generated Trade Confirmation report within 5 to 10 minutes.
        early = datetime(2027, 1, 15, 5, 30, tzinfo=timezone.utc)
        self.assertTrue(self.read_trades(now=early))
        self.assertEqual(self.proof()["covered_until"], "2027-01-15T04:30:00Z")

    def test_the_cash_querys_trades_section_is_no_proof(self):
        # An Activity statement is refreshed once a day and its securities day ends at IBKR's 8:20 p.m. cutoff, so
        # only a Trade Confirmation statement is a proof (ADR 0019, amended 2026-10-27).
        statement = with_trades(fixture("statement.xml"), ("700000302", "20270114;101500"))
        self.assertTrue(self.read(FakeFlex(statements=(statement,)), now=self.MORNING), self.out.getvalue())
        proof = self.proof()
        self.assertEqual(proof["state"], "none")
        self.assertIn("TI_IBKR_FLEX_TRADES_QUERY_ID", proof["reason"])

    def test_no_trades_query_is_no_proof_and_no_failure(self):
        self.assertTrue(self.read(FakeFlex(), now=self.MORNING))
        self.assertEqual(self.proof()["state"], "none")

    def test_an_activity_statement_named_as_the_trades_query_is_set_aside(self):
        statement = with_trades(fixture("statement.xml"), ("700000302", "20270114;101500"))
        self.assertFalse(self.read_trades(statement))
        self.assert_proof_set_aside("Trade Confirmations")

    def test_a_trades_query_without_its_section_is_set_aside(self):
        self.assertFalse(self.read_trades("statement.xml"))
        self.assert_proof_set_aside("Trade Confirmations")

    def test_a_trades_query_set_aside_leaves_no_proof_and_the_cash_written(self):
        class Expired(FakeFlex):
            def __call__(self, url, params):
                if url == flex.SEND_REQUEST_URL and params.get("q") == "654321":
                    self.calls.append((url, dict(params)))
                    return fixture("send_expired.xml")
                return super().__call__(url, params)
        self.assertFalse(self.read_trades(service=Expired()))
        self.assert_proof_set_aside("1012")
        self.assertEqual(len(self.records()), 2)
        self.assertEqual(self.status()["state"], "read")

    def test_a_rejected_trades_query_names_the_trades_querys_setting_not_the_cash_querys(self):
        class Rejected(FakeFlex):
            def __call__(self, url, params):
                if url == flex.SEND_REQUEST_URL and params.get("q") == "654321":
                    self.calls.append((url, dict(params)))
                    return fixture("send_expired.xml")
                return super().__call__(url, params)
        self.assertFalse(self.read_trades(service=Rejected()))
        reason = self.assert_proof_set_aside("1012", "TI_IBKR_FLEX_TOKEN", "TI_IBKR_FLEX_TRADES_QUERY_ID")
        self.assertIn("token expired: generate a new one with that account's paper login", reason["reason"])
        self.assertNotIn("TI_IBKR_FLEX_QUERY_ID", reason["reason"])
        self.assertNotIn("654321", json.dumps(reason), "a query ID's value is never printed")
        self.assertEqual(self.status()["state"], "read", "the cash reading is not set aside by the trades query")

    def test_a_rejected_cash_query_still_names_the_cash_querys_setting(self):
        self.assertFalse(self.read_trades(service=FakeFlex(send="send_expired.xml")))
        status = self.status()
        self.assertEqual(status["state"], "set-aside")
        self.assertIn("TI_IBKR_FLEX_QUERY_ID", status["reason"])
        self.assertNotIn("TI_IBKR_FLEX_TRADES_QUERY_ID", status["reason"])
        self.assertNotIn(QUERY, status["reason"])
        self.assertNotIn(TOKEN, status["reason"])

    def test_an_execution_dated_by_day_alone_is_set_aside(self):
        self.assertFalse(self.read_trades(confirms(("700000303", "20270114"))))
        self.assert_proof_set_aside("700000303")

    def test_an_execution_of_another_account_is_set_aside(self):
        self.assertFalse(self.read_trades(confirms(("700000304", "20270114;163000", "EXECUTION", "DU0000998"))))
        self.assert_proof_set_aside("another account")

    def test_a_summary_row_sets_the_proof_aside(self):
        # A summary totals executions it does not list: what it stands for cannot be checked.
        for level in ("SUMMARY", "SYMBOL_SUMMARY", "ASSET_SUMMARY"):
            with self.subTest(level=level):
                self.assertFalse(self.read_trades(confirms(("700000305", "20270114;101500", level))))
                self.assert_proof_set_aside(level)

    def test_a_summary_only_section_sets_the_proof_aside(self):
        self.assertFalse(self.read_trades(confirms(("", "", "SYMBOL_SUMMARY"))))
        self.assert_proof_set_aside("SYMBOL_SUMMARY")

    def test_an_unknown_element_in_the_section_sets_the_proof_aside(self):
        extra = b'        <Execution accountId="DU0000001" dateTime="20270114;210000" tradeID="700000306"/>\n'
        self.assertFalse(self.read_trades(confirms(extra=extra)))
        self.assert_proof_set_aside("Execution")

    def test_an_element_inside_a_row_sets_the_proof_aside(self):
        xml = confirms(("700000307", "20270114;101500")).replace(
            b'levelOfDetail="EXECUTION"/>', b'levelOfDetail="EXECUTION"><Leg tradeID="9"/></TradeConfirm>')
        self.assertFalse(self.read_trades(xml))
        self.assert_proof_set_aside("700000307")

    def test_an_empty_section_is_a_proof_of_none(self):
        self.assertTrue(self.read_trades(confirms()), self.out.getvalue())
        self.assertEqual((self.proof()["state"], self.proof()["executions"]), ("read", []))

    def test_a_cash_reading_set_aside_still_writes_the_proof_state(self):
        self.assertFalse(self.read_trades(service=FakeFlex(send="send_expired.xml")))
        self.assertEqual(self.proof()["state"], "set-aside")

    def test_a_reading_sets_the_proof_aside_before_it_asks_ibkr(self):
        # A reading stopped part way (its unit's timeout, a kill) leaves a proof set aside, never the last one.
        seen = []
        self.read_trades(confirms())
        self.assertEqual(self.proof()["state"], "read", "setup: a proof read by the reading before")
        service = FakeFlex(statements=("statement.xml", "trade_confirms.xml"))

        def watched(url, params):
            seen.append(self.proof())
            return service(url, params)
        self.read_trades(service=watched)
        self.assertEqual(seen[0]["state"], "set-aside")
        self.assertIn("not finished", seen[0]["reason"])

    def test_a_proof_that_cannot_be_set_aside_never_stops_the_cash_and_is_removed(self):
        # The proof's own file failing (here a directory where its temporary copy goes) never stops a transfer being
        # recorded, and the earlier proof is removed, so the morning delivery finds none (step 5 of the module).
        self.read_trades(confirms())
        self.assertEqual(self.proof()["state"], "read", "setup: a proof read by the reading before")
        Path(flex.executions_path(str(self.ledger)) + ".tmp").mkdir()
        self.ledger.unlink()
        self.assertFalse(self.read_trades())
        self.assertEqual(len(self.records()), 2, "the cash ledger is written")
        self.assertEqual(self.status()["state"], "read")
        self.assertFalse(Path(flex.executions_path(str(self.ledger))).exists(), "no earlier proof is left standing")
        self.assertIn("executions proof", self.out.getvalue())

    def test_the_earlier_proofs_removal_is_made_durable(self):
        self.read_trades(confirms())
        Path(flex.executions_path(str(self.ledger)) + ".tmp").mkdir()
        events = []
        real_unlink, real_sync = flex.os.unlink, flex._sync_directory

        def unlink(path):
            events.append(("unlink", Path(path).name))
            real_unlink(path)

        def sync(path):
            events.append(("sync", path))
            real_sync(path)
        with unittest.mock.patch.object(flex.os, "unlink", unlink), \
                unittest.mock.patch.object(flex, "_sync_directory", sync):
            self.read_trades()
        first = events.index(("unlink", flex.EXECUTIONS_NAME))
        self.assertIn(("sync", str(self.dir)), events[first + 1:first + 2],
                      "the folder is synced right after the earlier proof is removed")

    def test_the_proof_is_set_aside_before_the_status_says_running(self):
        order = []
        real = flex._write_whole

        def watched(path, text, **kwargs):
            order.append(Path(path).name)
            real(path, text, **kwargs)
        with unittest.mock.patch.object(flex, "_write_whole", watched):
            self.read_trades()
        self.assertEqual(order[:2], [flex.EXECUTIONS_NAME, self.ledger.name + flex.STATUS_SUFFIX])

    def test_the_proof_reader_refuses_times_at_the_edge_of_the_calendar(self):
        self.read_trades(confirms())
        path = Path(flex.executions_path(str(self.ledger)))
        good = json.loads(path.read_text())
        for edge in ("0001-01-01T00:00:00Z", "9999-12-31T23:59:59Z"):
            with self.subTest(edge=edge):
                path.write_text(json.dumps(dict(good, checked_at=edge, fetched_at=edge, covered_until=edge)))
                with self.assertRaises(flex.StatementRefused):
                    flex.read_executions(str(path), ACCOUNT)

    def test_the_proof_reader_reads_what_the_reader_wrote(self):
        self.read_trades(confirms(("700000301", "20270114;163000")))
        proof = flex.read_executions(flex.executions_path(str(self.ledger)), ACCOUNT)
        self.assertEqual(proof.covered_until, datetime(2027, 1, 15, 5, 0, tzinfo=timezone.utc))
        self.assertEqual(proof.from_day, date(2027, 1, 8))
        self.assertEqual(proof.executions, [("700000301", datetime(2027, 1, 14, 21, 30, tzinfo=timezone.utc))])

    def test_the_proof_reader_refuses_a_file_not_as_written(self):
        self.read_trades(confirms())
        path = Path(flex.executions_path(str(self.ledger)))
        good = json.loads(path.read_text())
        bad = ["", "{}", '{"state": "read"}', "not json", '{"state": []}', '{"state": {"a": 1}}', "[]", "3",
               json.dumps(dict(good, covered_until="2027-01-16T05:00:00Z")),
               json.dumps(dict(good, fetched_at="2027-01-14T10:30:00Z")),
               json.dumps(dict(good, from_date="20270116")),
               json.dumps(dict(good, executions=[{"id": "x", "at": 3}])),
               json.dumps(dict(good, executions=[["x", "2027-01-14T10:30:00Z"]])),
               json.dumps(dict(good, account_id=None))]
        for text in bad:
            with self.subTest(text=text):
                path.write_text(text)
                with self.assertRaises(flex.StatementRefused):
                    flex.read_executions(str(path), ACCOUNT)

    def test_the_proof_reader_refuses_another_accounts_proof_without_naming_either(self):
        self.read_trades(confirms())
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.read_executions(flex.executions_path(str(self.ledger)), "DU0000998")
        self.assertIn("another account", str(caught.exception))
        self.assertNotIn(ACCOUNT, str(caught.exception))
        self.assertNotIn("DU0000998", str(caught.exception))


class CommandTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        # The ledger's folder is a child of a Flex state root of this test's own (HarnessIsolationTests).
        self.dir = Path(tmp.name) / "flex" / "boost"
        self.dir.mkdir(parents=True)
        self.log = self.dir / "run-1.log"
        approval = run_approval(ACCOUNT, starting_book=({}, 8000.0))
        approval["approved_at"] = "2027-01-12T14:00:00Z"  # on the statement's first day, before that session's close
        engine = LoggedEngine(str(self.log), approval=approval)
        snapshot(engine, "s1", "2027-01-13T21:00:00Z", 8530.0)
        snapshot(engine, "s2", "2027-01-14T21:00:00Z", 11030.0)
        self.secrets = self.dir / "secrets"
        self.secrets.write_text("MASSIVE_API_KEY=x\nTI_IBKR_FLEX_TOKEN={}\nTI_IBKR_FLEX_QUERY_ID={}\n".format(
            TOKEN, QUERY))
        self.account = self.dir / "account"
        self.account.write_text("IBKR_ACCOUNT_BOOST={}\nIBKR_ACCOUNT_TRAD_IRA=DU0000777\n".format(ACCOUNT))
        self.ledger = self.dir / "cash-movements.jsonl"

    def run_command(self, service, secrets=None, instance="boost", now=datetime(2027, 1, 16, 2, 30, tzinfo=timezone.utc)):
        err = io.StringIO()
        code = main(["flex", "--secrets", str(secrets or self.secrets), "--account-secrets", str(self.account),
                     "--instance", instance, "--engine-log", str(self.log),
                     "--ledger", str(self.ledger)], err=err, flex_get=service, flex_sleep=lambda s: None,
                    now=lambda: now)
        return code, err.getvalue()

    def test_a_reading_exits_0(self):
        code, said = self.run_command(FakeFlex())
        self.assertEqual(code, 0, said)
        self.assertEqual(len(self.ledger.read_text().splitlines()), 2)
        self.assertNotIn(TOKEN, said)
        self.assertNotIn(ACCOUNT, said)

    def test_flex_credentials_come_from_one_file(self):
        token = "TI_IBKR_FLEX_TOKEN"
        cash = "TI_IBKR_FLEX_QUERY_ID"
        trades = "TI_IBKR_FLEX_TRADES_QUERY_ID"
        cases = (
            ("none", {}, "secrets file", None),
            ("all", {token: "local-token", cash: "local-cash", trades: "local-trades"}, "account file", None),
            ("cash only", {token: "local-token", cash: "local-cash"}, "account file", None),
            ("query without token", {cash: "local-cash"}, None, token),
            ("token only", {token: "local-token"}, None, cash),
        )
        for shared in (True, False):
            for name, local, source, missing in cases:
                with self.subTest(shared=shared, account=name):
                    self.secrets.write_text("".join("{}={}\n".format(k, v) for k, v in
                        {token: "shared-token", cash: "shared-cash", trades: "shared-trades"}.items())
                        if shared else "MASSIVE_API_KEY=synthetic\n")
                    self.account.write_text("IBKR_ACCOUNT_BOOST={}\n".format(ACCOUNT) +
                        "".join("{}={}\n".format(k, v) for k, v in local.items()))
                    expected_missing = missing or (token if not local and not shared else None)
                    with unittest.mock.patch.object(flex, "read_once", return_value=True) as read:
                        code, said = self.run_command(FakeFlex())
                    for value in ("local-token", "local-cash", "local-trades",
                                  "shared-token", "shared-cash", "shared-trades"):
                        self.assertNotIn(value, said)
                    if expected_missing:
                        self.assertEqual(code, 1)
                        read.assert_not_called()
                        self.assertIn(expected_missing, said)
                        self.assertIn("exactly one filled-in", said)
                    else:
                        self.assertEqual(code, 0)
                        self.assertIn(source, said)
                        read.assert_called_once()
                        expected = local if local else {token: "shared-token", cash: "shared-cash",
                                                       trades: "shared-trades"}
                        self.assertEqual(read.call_args.args[:3], (expected[token], expected[cash], ACCOUNT))
                        self.assertEqual(read.call_args.kwargs["trades_query_id"], expected.get(trades))

    def test_malformed_account_flex_lines_are_refused_without_fallback(self):
        keys = ("TI_IBKR_FLEX_TOKEN", "TI_IBKR_FLEX_QUERY_ID", "TI_IBKR_FLEX_TRADES_QUERY_ID")
        for key in keys:
            for bad in ("", '"synthetic"', "'synthetic'", "syn thetic", " synthetic", "synthetic ",
                        "synthetic\n{}=second-synthetic".format(key)):
                with self.subTest(key=key, bad=bad):
                    self.account.write_text("IBKR_ACCOUNT_BOOST={}\n".format(ACCOUNT) + "".join(
                        "{}={}\n".format(k, bad if k == key else "synthetic") for k in keys))
                    service = FakeFlex()
                    code, said = self.run_command(service)
                    self.assertEqual((code, service.calls), (1, []))
                    self.assertIn(key, said)
                    self.assertNotIn("synthetic", said)

    def test_an_ira_never_reads_the_shared_flex_values(self):
        # An IRA's paper account has its own IBKR login, so its reader refuses rather than use secrets.env's
        # token, which belongs to Boost's login (docs/manual/reconciliation.md, "What you set up once").
        for instance in ("trad-ira", "roth-ira"):
            with self.subTest(instance=instance):
                self.account.write_text("IBKR_ACCOUNT_TRAD_IRA=DU0000777\nIBKR_ACCOUNT_ROTH_IRA=DU0000778\n")
                with unittest.mock.patch.object(flex, "read_once", return_value=True) as read:
                    code, said = self.run_command(FakeFlex(), instance=instance)
                self.assertEqual(code, 1)
                read.assert_not_called()
                self.assertIn("account file", said)
                self.assertIn("TI_IBKR_FLEX_TOKEN", said)
                self.assertNotIn(TOKEN, said)

    def test_a_flex_line_that_is_not_exactly_a_known_key_is_refused(self):
        # A typo, an indent or an export prefix must not drop a value silently or fall back to secrets.env.
        good = "TI_IBKR_FLEX_TOKEN=synthetic\nTI_IBKR_FLEX_QUERY_ID=synthetic\n"
        for bad in ("  TI_IBKR_FLEX_TOKEN=synthetic\n  TI_IBKR_FLEX_QUERY_ID=synthetic\n",
                    "export TI_IBKR_FLEX_TOKEN=synthetic\nexport TI_IBKR_FLEX_QUERY_ID=synthetic\n",
                    good + "TI_IBKR_FLEX_TRADES_QUERY_ID =synthetic\n",
                    good + "TI_IBKR_FLEX_TRADE_QUERY_ID=synthetic\n",
                    good + "\tTI_IBKR_FLEX_TRADES_QUERY_ID=synthetic\n"):
            for instance in ("boost", "trad-ira"):
                with self.subTest(bad=bad, instance=instance):
                    self.account.write_text("IBKR_ACCOUNT_BOOST={}\nIBKR_ACCOUNT_TRAD_IRA=DU0000777\n".format(
                        ACCOUNT) + bad)
                    with unittest.mock.patch.object(flex, "read_once", return_value=True) as read:
                        code, said = self.run_command(FakeFlex(), instance=instance)
                    self.assertEqual(code, 1, said)
                    read.assert_not_called()
                    self.assertIn("TI_IBKR_FLEX", said)
                    self.assertNotIn("synthetic", said)

    def test_the_shipped_ira_template_filled_in_is_read(self):
        # The example's comments name the Flex keys; only assignments count (deploy/etc/accounts/trad-ira.env.example).
        template = (repo / "deploy/etc/accounts/trad-ira.env.example").read_text()
        self.assertIn("TI_IBKR_FLEX", "".join(l for l in template.splitlines() if l.startswith("#")))
        self.account.write_text(template.replace("IBKR_ACCOUNT_TRAD_IRA=", "IBKR_ACCOUNT_TRAD_IRA=DU0000777") +
                                "TI_IBKR_FLEX_TOKEN=local-token\nTI_IBKR_FLEX_QUERY_ID=local-cash\n"
                                "TI_IBKR_FLEX_TRADES_QUERY_ID=local-trades\n")
        with unittest.mock.patch.object(flex, "read_once", return_value=True) as read:
            code, said = self.run_command(FakeFlex(), instance="trad-ira")
        self.assertEqual(code, 0, said)
        self.assertEqual(read.call_args.args[:3], ("local-token", "local-cash", "DU0000777"))
        self.assertEqual(read.call_args.kwargs["trades_query_id"], "local-trades")

    def test_a_rejected_account_token_points_at_the_account_file(self):
        self.account.write_text(self.account.read_text() +
                                "TI_IBKR_FLEX_TOKEN={}\nTI_IBKR_FLEX_QUERY_ID={}\n".format(TOKEN, QUERY))
        code, said = self.run_command(FakeFlex(send="send_expired.xml"))
        self.assertEqual(code, 1)
        status = json.loads(Path(str(self.ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertIn("account file", status["reason"])
        self.assertNotIn("in the secrets file", status["reason"])
        self.assertNotIn(TOKEN, said + status["reason"])

    def test_trades_query_without_account_token_is_refused(self):
        self.account.write_text(self.account.read_text() + "TI_IBKR_FLEX_TRADES_QUERY_ID=local-trades\n")
        service = FakeFlex()
        code, said = self.run_command(service)
        self.assertEqual((code, service.calls), (1, []))
        self.assertIn("TI_IBKR_FLEX_TOKEN", said)
        self.assertNotIn("local-trades", said)

    def test_the_reading_stamps_the_clock_its_caller_gives(self):
        # The CLI passes its clock to the reader, so a reading on a named day does not depend on the real date.
        code, said = self.run_command(FakeFlex(), now=datetime(2027, 1, 16, 2, 30, tzinfo=timezone.utc))
        self.assertEqual(code, 0, said)
        status = json.loads(Path(str(self.ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertEqual(status["checked_at"], "2027-01-16T02:30:00Z")

    def test_the_instance_names_its_account_line(self):
        # The IRA instance reads its own line, so a statement for the Boost account is refused as another's.
        self.account.write_text(self.account.read_text() +
                                "TI_IBKR_FLEX_TOKEN={}\nTI_IBKR_FLEX_QUERY_ID={}\n".format(TOKEN, QUERY))
        code, said = self.run_command(FakeFlex(), instance="trad-ira")
        self.assertEqual(code, 1)
        self.assertIn("not this instance's account", said)

    def assert_expiry_for_failure_hook(self, result):
        code, said = result
        self.assertEqual(code, 1)
        self.assertEqual(said.splitlines()[-1],
                         "flex: error 1012: token expired: generate a new one with that account's paper login")
        for secret in (TOKEN, ACCOUNT, QUERY, "654321"):
            self.assertNotIn(secret, said)

    def test_cash_expiry_is_last_even_without_a_trades_query(self):
        self.assert_expiry_for_failure_hook(self.run_command(FakeFlex(send="send_expired.xml")))

    def run_with_failed_cash_status(self, service):
        status_path = str(self.ledger) + flex.STATUS_SUFFIX
        write = flex._write_whole

        def disk_full(path, text):
            if path == status_path and json.loads(text)["state"] != "running":
                raise OSError("disk full " + TOKEN)
            write(path, text)

        with unittest.mock.patch.object(flex, "_write_whole", disk_full):
            code, said = self.run_command(service)
        self.assertEqual(code, 1)
        self.assertIn("cash status cannot be written: disk full", said)
        self.assertNotIn(TOKEN, said)
        self.assertEqual(json.loads(Path(status_path).read_text())["state"], "running")
        self.assertEqual(json.loads(Path(flex.executions_path(str(self.ledger))).read_text())["state"],
                         flex.PROOF_SET_ASIDE)
        return code, said

    def test_cash_expiry_is_last_when_final_cash_status_write_fails(self):
        self.assert_expiry_for_failure_hook(self.run_with_failed_cash_status(FakeFlex(send="send_expired.xml")))

    def test_failed_final_cash_status_alone_fails_without_expiry(self):
        _, said = self.run_with_failed_cash_status(FakeFlex())
        self.assertNotIn("token expired", said)
        self.assertNotIn("account capabilities", said)
        self.assertFalse(Path(str(self.ledger) + flex.ACCOUNT_CAPABILITIES_SUFFIX).exists())

    def test_trades_expiry_is_last_after_successful_cash_read(self):
        class ExpiredTrades(FakeFlex):
            def __call__(self, url, params):
                if url == flex.SEND_REQUEST_URL and params.get("q") == "654321":
                    return fixture("send_expired.xml")
                return super().__call__(url, params)

        self.secrets.write_text(self.secrets.read_text() + "TI_IBKR_FLEX_TRADES_QUERY_ID=654321\n")
        self.assert_expiry_for_failure_hook(self.run_command(ExpiredTrades()))
        self.assertEqual(json.loads(Path(str(self.ledger) + flex.STATUS_SUFFIX).read_text())["state"], "read")

    def test_resolve_records_the_owners_decision_and_reads_nothing(self):
        err = io.StringIO()
        service = FakeFlex()
        Path(str(self.ledger) + flex.STATUS_SUFFIX).write_text(json.dumps(
            {"state": "ambiguous-transfer", "ambiguous": ["900000230", "900000231"]}))
        code = main(["flex", "--ledger", str(self.ledger), "--resolve", "900000230=after-approval",
                     "--resolve", "900000231=in-first-book"], err=err, flex_get=service)
        self.assertEqual((code, service.calls), (0, []), err.getvalue())
        self.assertEqual(flex.read_resolutions(str(self.ledger) + flex.RESOLUTIONS_SUFFIX),
                         {"900000230": "after-approval", "900000231": "in-first-book"})

    def test_resolve_refuses_a_resolutions_file_not_utf8_in_one_line_and_leaves_it(self):
        Path(str(self.ledger) + flex.STATUS_SUFFIX).write_text(json.dumps(
            {"state": "ambiguous-transfer", "ambiguous": ["900000230"]}))
        resolutions = Path(str(self.ledger) + flex.RESOLUTIONS_SUFFIX)
        resolutions.write_bytes(b'{"9000\xff0231": "in-first-book"}\n')
        err = io.StringIO()
        self.assertEqual(main(["flex", "--ledger", str(self.ledger), "--resolve", "900000230=after-approval"],
                              err=err), 1)
        (line,) = err.getvalue().splitlines()
        self.assertTrue(line.startswith("refused: the resolutions file {} is not UTF-8 text".format(resolutions)), line)
        self.assertEqual(resolutions.read_bytes(), b'{"9000\xff0231": "in-first-book"}\n')

    def test_resolve_refuses_a_decision_it_does_not_know(self):
        for bad in ("900000230", "900000230=maybe", "=after-approval"):
            with self.subTest(bad=bad):
                err = io.StringIO()
                self.assertEqual(main(["flex", "--ledger", str(self.ledger), "--resolve", bad], err=err), 1)
                self.assertIn("in-first-book", err.getvalue())
        self.assertFalse(Path(str(self.ledger) + flex.RESOLUTIONS_SUFFIX).exists())

    def test_a_reading_needs_its_secrets_engine_log_and_instance(self):
        err = io.StringIO()
        self.assertEqual(main(["flex", "--ledger", str(self.ledger)], err=err, flex_get=FakeFlex()), 1)
        self.assertIn("--secrets", err.getvalue())

    def test_the_trades_query_id_is_read_when_its_line_is_filled_in(self):
        self.secrets.write_text(self.secrets.read_text() + "TI_IBKR_FLEX_TRADES_QUERY_ID=654321\n")
        service = FakeFlex(statements=("statement.xml", "trade_confirms.xml"))
        code, said = self.run_command(service)
        self.assertEqual(code, 0, said)
        self.assertEqual([p.get("q") for u, p in service.calls if u == flex.SEND_REQUEST_URL], [QUERY, "654321"])

    def test_an_empty_trades_query_line_asks_only_the_cash_query(self):
        self.secrets.write_text(self.secrets.read_text() + "TI_IBKR_FLEX_TRADES_QUERY_ID=\n")
        service = FakeFlex()
        code, said = self.run_command(service)
        self.assertEqual(code, 0, said)
        self.assertEqual([p.get("q") for u, p in service.calls if u == flex.SEND_REQUEST_URL], [QUERY])

    def test_a_missing_token_is_refused_before_anything_is_asked(self):
        bare = self.dir / "bare"
        bare.write_text("TI_IBKR_FLEX_TOKEN=\nTI_IBKR_FLEX_QUERY_ID={}\n".format(QUERY))
        service = FakeFlex()
        code, said = self.run_command(service, secrets=bare)
        self.assertEqual((code, service.calls), (1, []))
        self.assertIn("TI_IBKR_FLEX_TOKEN", said)


class HarnessIsolationTests(unittest.TestCase):
    """The token lock is an flock on the ledger folder's parent (token_root), so a harness whose ledger folder is
    the system temporary folder's direct child would lock the temporary folder itself, which every concurrent test
    run on the machine shares: one run's reading then finds the token busy while another's holds it."""

    def test_every_harness_holds_the_token_lock_inside_its_own_temporary_folder(self):
        for harness in (ReadOnceHarness, CommandTests):
            case = harness("setUp")
            case.setUp()
            try:
                own = Path(tempfile.gettempdir()).resolve()
                root = Path(flex.token_root(str(case.ledger))).resolve()
                self.assertNotEqual(root, own, harness.__name__)
                self.assertIn(own, root.parents, harness.__name__)
                self.assertNotEqual(root.parent, own, "{}: the token root is a temporary folder of its own, not "
                                                      "inside one".format(harness.__name__))
            finally:
                case.doCleanups()


class DeploymentTests(unittest.TestCase):
    """The daily job (deploy/systemd/ti-flex@.*): after the close, one instance per account, its own files only."""

    def setUp(self):
        self.service = (repo / "deploy/systemd/ti-flex@.service").read_text()
        self.timer = (repo / "deploy/systemd/ti-flex@.timer").read_text()

    def test_one_template_serves_every_instance(self):
        self.assertFalse((repo / "deploy/systemd/ti-flex-boost.service").exists())
        self.assertFalse((repo / "deploy/systemd/ti-flex-boost.timer").exists())
        self.assertRegex(self.timer, r"(?m)^Unit=ti-flex@%i\.service$")

    def test_the_timer_fires_each_weekday_morning_before_the_data_job(self):
        # The executions proof the morning delivery needs (ADR 0019, amended 2026-10-27) is read before the data
        # job's first firing at 06:05 New York, and again before each later one.
        times = re.findall(r"(?m)^OnCalendar=Mon\.\.Fri ([0-9]{2}:[0-9]{2}) America/New_York$", self.timer)
        self.assertEqual(times, ["05:30", "06:30", "07:30"])
        self.assertRegex(self.timer, r"(?m)^Persistent=true$")

    def test_the_service_reads_the_flex_secrets_and_the_instances_account_file(self):
        # Both from the copies ti-unlock decrypts into a root-only tmpfs after
        # each boot, each asserted, so a locked server refuses the reading
        # and names the file (ADR 0028).
        for source in ("/run/trend-investing/secrets/units/flex.env", "/run/trend-investing/secrets/accounts/%i.env"):
            self.assertRegex(self.service, r"(?m)^AssertPathExists={}$".format(re.escape(source)))
        self.assertIn("LoadCredential=secrets:/run/trend-investing/secrets/units/flex.env", self.service)
        self.assertIn("LoadCredential=account:/run/trend-investing/secrets/accounts/%i.env", self.service)
        self.assertRegex(self.service, r"(?m)^ExecStart=.* -m adapter\.ibkr flex --secrets %d/secrets "
                                       r"--account-secrets %d/account --instance %i ")
        self.assertIn("--engine-log /var/lib/trend-investing/engines/%i/${TI_RUN}.log", self.service)
        self.assertIn("--ledger /var/lib/trend-investing/flex/%i/cash-movements.jsonl", self.service)
        self.assertIn("costs ledger", self.service, "the costs ledger sits beside the cash ledger, in the same folder")
        self.assertRegex(self.service, r"(?m)^ReadWritePaths=/var/lib/trend-investing/flex/%i$")
        self.assertRegex(self.service, r"(?m)^ReadOnlyPaths=/var/lib/trend-investing/engines/%i$")

    def test_the_unit_outlasts_the_readers_worst_case(self):
        # For each of the two queries, SendRequest, then every GetStatement attempt, each to its request timeout,
        # and the waits between them.
        # A 1018 answer adds its backoff and one more request, at most len(RATE_BACKOFF) times a query; the
        # trades query waits QUERY_GAP after the cash query; the rate's own waits are each under a minute.
        requests = 1 + flex.GENERATION_ATTEMPTS + len(flex.RATE_BACKOFF)
        per_query = (flex.REQUEST_TIMEOUT * requests + flex.GENERATION_WAIT * (flex.GENERATION_ATTEMPTS - 1)
                     + sum(flex.RATE_BACKOFF) + flex.MIN_REQUEST_GAP * requests)
        # The wait for the token, the fixed minute its holder waits before its first request, and the gap between
        # the queries.
        worst = flex.TOKEN_LOCK_WAIT + 2 * per_query + flex.QUERY_GAP + flex.TOKEN_COOLDOWN
        minutes = int(re.search(r"(?m)^TimeoutStartSec=([0-9]+)min$", self.service).group(1))
        self.assertGreater(minutes * 60, worst)

    def test_every_instance_has_its_account_file_stub(self):
        # The unit's LoadCredential of accounts/%i.env needs the file, so provision.sh writes each, named only, and
        # the reader then refuses it with the line it needs filled in.
        provision = (repo / "deploy/provision.sh").read_text()
        for instance in flex.INSTANCES:
            with self.subTest(instance=instance):
                self.assertIn('write_stub "$etc/accounts/{0}.env" "$here/etc/accounts/{0}.env.example"'.format(
                    instance), provision)
                example = (repo / "deploy/etc/accounts/{}.env.example".format(instance)).read_text()
                self.assertRegex(example, r"(?m)^{}=$".format(flex.account_key(instance)))
                with self.assertRaises(flex.StatementRefused) as caught:
                    flex.read_key(str(repo / "deploy/etc/accounts/{}.env.example".format(instance)),
                                  flex.account_key(instance))
                self.assertIn(flex.account_key(instance), str(caught.exception))

    def test_the_secrets_example_names_the_flex_lines(self):
        example = (repo / "deploy/etc/secrets.env.example").read_text()
        self.assertRegex(example, r"(?m)^TI_IBKR_FLEX_TOKEN=$")
        self.assertRegex(example, r"(?m)^TI_IBKR_FLEX_QUERY_ID=$")
        self.assertRegex(example, r"(?m)^TI_IBKR_FLEX_TRADES_QUERY_ID=$")



class DividendTests(ReadOnceHarness):
    """The dividends file (ADR 0019, amended 2026-12-12): the reader's own dividend record, one per IBKR row, which
    an engine upgrade maps to ADR 0024's dividend; written only with the dividends switch on. Every row is
    synthetic."""

    DIVIDEND_ROW = (b'        <CashTransaction accountId="DU0000001" currency="USD" type="Dividends" '
                    b'dateTime="20270113" amount="12.34" transactionID="900000103" levelOfDetail="DETAIL" '
                    b'symbol="SPY"/>\n')

    @property
    def dividends_file(self):
        return self.dir / flex.DIVIDENDS_NAME

    def dividends(self):
        return [json.loads(line) for line in self.dividends_file.read_text().splitlines()]

    def dividends_status(self):
        return json.loads(Path(str(self.dividends_file) + flex.STATUS_SUFFIX).read_text())

    def with_dividends(self, *rows):
        """statement.xml with its one dividend row replaced by rows, each (ID, type, dateTime, amount, symbol)."""
        xml = fixture("statement.xml")
        assert self.DIVIDEND_ROW in xml
        lines = b"".join('        <CashTransaction accountId="DU0000001" currency="USD" type="{}" dateTime="{}" '
                         'amount="{}" transactionID="{}" levelOfDetail="DETAIL" symbol="{}"/>\n'.format(
                             ibkr_type, when, amount, ident, symbol).encode()
                         for ident, ibkr_type, when, amount, symbol in rows)
        return xml.replace(self.DIVIDEND_ROW, lines)

    def read_dividends(self, statement, on=True, now=datetime(2027, 1, 16, 2, 30, tzinfo=timezone.utc)):
        return flex.read_once(TOKEN, QUERY, ACCOUNT, str(self.log), str(self.ledger),
                              get=FakeFlex(statements=(statement,)), sleep=lambda s: None,
                              now=lambda: now, err=self.out, dividends=on)

    @staticmethod
    def latest_total(records):
        """The sum of each posting's latest value: a restatement replaces the value before it."""
        latest = {}
        for record in records:
            latest[record["payload"]["transaction_id"]] = Decimal(repr(record["payload"]["cash_amount"]))
        return sum(latest.values(), Decimal(0))

    def test_a_dividend_and_its_withholding_explain_exactly_the_net_cash_change(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"),
            ("900000302", "Withholding Tax", "20270113", "-15.00", "SPY"))), self.out.getvalue())
        self.assertEqual(self.dividends(), [
            {"id": "ibkr-flex:900000301", "type": "ibkr-flex.dividend", "schema_version": 1,
             "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
             "payload": {"kind": "dividend", "posting": "dividend", "symbol": "SPY",
                         "effective_at": "2027-01-13T05:00:00Z", "cash_amount": 100.0, "currency": "USD",
                         "transaction_id": "900000301"}},
            {"id": "ibkr-flex:900000302", "type": "ibkr-flex.dividend", "schema_version": 1,
             "event_time": "2027-01-13T05:00:00Z", "source": "ibkr-flex",
             "payload": {"kind": "dividend", "posting": "withholding-tax", "symbol": "SPY",
                         "effective_at": "2027-01-13T05:00:00Z", "cash_amount": -15.0, "currency": "USD",
                         "transaction_id": "900000302"}},
        ])
        self.assertEqual(self.latest_total(self.dividends()), Decimal("85.00"),
                         "the two records together are the net cash the dividend moved")
        self.assertEqual(self.dividends_status()["state"], "read")
        self.assertEqual(self.dividends_status()["dividends_written"], 2)

    def test_the_file_is_byte_for_byte_the_one_the_engines_decoder_is_tested_on(self):
        # internal/event TestTheFileTheReaderWritesIsRead decodes the same file, so the two sides cannot drift apart.
        tax = ("900000302", "Withholding Tax", "20270113", "-15.00", "SPY")
        for amount in ("100.00", "90.00"):
            self.assertTrue(self.read_dividends(self.with_dividends(
                ("900000301", "Dividends", "20270113", amount, "SPY"), tax)), self.out.getvalue())
        self.assertEqual(self.dividends_file.read_bytes(), fixture("dividends.jsonl"))

    def test_re_reading_the_same_statement_records_nothing_new(self):
        statement = self.with_dividends(("900000301", "Dividends", "20270113", "100.00", "SPY"),
                                        ("900000302", "Withholding Tax", "20270113", "-15.00", "SPY"))
        self.assertTrue(self.read_dividends(statement))
        first = self.dividends_file.read_bytes()
        self.assertTrue(self.read_dividends(statement))
        self.assertEqual(self.dividends_file.read_bytes(), first)
        self.assertEqual(self.dividends_status()["dividends_written"], 0)

    def test_a_reversal_restates_and_nets_to_zero(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "0", "SPY"))), self.out.getvalue())
        records = self.dividends()
        self.assertEqual([r["id"] for r in records], ["ibkr-flex:900000301", "ibkr-flex:900000301:restated:1"])
        self.assertEqual(records[0]["payload"]["cash_amount"], 100.0, "the first record is never changed")
        self.assertEqual(records[1]["payload"]["cash_amount"], 0.0)
        self.assertTrue(records[1]["note"].startswith(flex.RESTATED_NOTE))
        self.assertEqual(self.latest_total(records), Decimal(0))
        self.assertEqual(self.dividends_status()["restated"], 1)
        self.assertIn("900000301", self.out.getvalue())

    def test_a_reversal_ibkr_posts_as_a_row_of_its_own_nets_to_zero(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"),
            ("900000303", "Dividends", "20270114", "-100.00", "SPY"))))
        self.assertEqual(len(self.dividends()), 2)
        self.assertEqual(self.latest_total(self.dividends()), Decimal(0))

    def test_a_dividend_on_a_symbol_not_held_is_recorded_and_named(self):
        # The first run's starting book holds nothing (ReadOnceHarness.chain), so no symbol is held.
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000304", "Payment In Lieu Of Dividends", "20270113", "7.50", "XYZQ"))))
        self.assertEqual([r["payload"]["symbol"] for r in self.dividends()], ["XYZQ"])
        self.assertIn("XYZQ", self.out.getvalue())

    def test_a_dividend_before_the_first_runs_approval_day_is_not_written(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000306", "Dividends", "20270111", "5.00", "SPY"),
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        self.assertEqual([r["id"] for r in self.dividends()], ["ibkr-flex:900000301"])

    def test_with_the_switch_off_nothing_is_written_and_the_engines_inputs_are_byte_identical(self):
        statement = self.with_dividends(("900000301", "Dividends", "20270113", "100.00", "SPY"),
                                        ("900000302", "Withholding Tax", "20270113", "-15.00", "SPY"))

        engines = {p.name for p in self.dir.iterdir()}  # the first run's own files, before any reading

        def files():
            return {p.name: p.read_bytes() for p in self.dir.iterdir() if p.name not in engines}

        def clear():
            for p in self.dir.iterdir():
                if p.name not in engines:
                    p.unlink()

        self.assertTrue(self.read_dividends(statement, on=False))
        off = files()
        self.assertFalse(any(name.startswith(flex.DIVIDENDS_NAME) for name in off), "no dividends file, no status")
        # The same statement with no dividend row at all: the reader's files before dividends were recorded.
        clear()
        self.assertTrue(self.read_dividends(self.with_dividends(), on=False))
        without = files()
        clear()
        self.assertTrue(self.read_dividends(statement, on=True))
        on = files()
        self.assertEqual({n: on[n] for n in off}, off,
                         "switching dividends on changes no byte of a file the installed engine reads")
        self.assertEqual(set(on) - set(off), {flex.DIVIDENDS_NAME, flex.DIVIDENDS_NAME + flex.STATUS_SUFFIX,
                                              flex.DIVIDENDS_NAME + flex.COVERAGE_SUFFIX})
        self.assertEqual(set(without), set(off))
        for name in set(off) - {"cash-movements.jsonl" + flex.STATUS_SUFFIX}:
            self.assertEqual(off[name], without[name], name)

    def test_a_first_dividends_reading_that_starts_after_the_approval_day_is_a_coverage_gap(self):
        # The cash ledger read the approval day before the switch was on; the dividends file keeps its own period.
        self.assertTrue(self.read_dividends(self.with_dividends(), on=False))
        late = self.with_dividends(("900000301", "Dividends", "20270114", "100.00", "SPY")).replace(
            b'fromDate="20270112"', b'fromDate="20270113"')
        self.assertFalse(self.read_dividends(late))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")
        self.assertFalse(self.dividends_file.exists())
        self.assertEqual(self.status()["state"], "read", "the transfers are still recorded")

    def test_the_dividends_status_names_its_period(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        self.assertEqual(self.dividends_status()["period"], ["20270112", "20270115"])
        self.assertEqual(self.dividends_status()["covered_to"], "20270114")

    def test_re_reading_after_restatements_writes_nothing_and_numbers_the_next(self):
        for amount in ("100.00", "0", "0"):
            self.assertTrue(self.read_dividends(self.with_dividends(
                ("900000301", "Dividends", "20270113", amount, "SPY"))), self.out.getvalue())
        self.assertEqual(len(self.dividends()), 2, "an unchanged re-read after a restatement writes nothing")
        self.assertEqual(self.dividends_status()["state"], "read")
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "40.00", "SPY"))), self.out.getvalue())
        self.assertEqual([r["id"] for r in self.dividends()], [
            "ibkr-flex:900000301", "ibkr-flex:900000301:restated:1", "ibkr-flex:900000301:restated:2"])

    def test_a_damaged_dividends_file_sets_the_dividends_aside_alone(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        first = json.loads(self.dividends_file.read_text().splitlines()[0])
        oversized = dict(first, id="ibkr-flex:900000399",
                         payload=dict(first["payload"], transaction_id="900000399", cash_amount=10 ** 400))
        for damage in (b'{"id": "torn', b'{"id": "foreign"}\n', (json.dumps(oversized) + "\n").encode()):
            with self.subTest(damage=damage):
                kept = self.dividends_file.read_bytes()
                self.dividends_file.write_bytes(kept + damage)
                self.assertFalse(self.read_dividends(self.with_dividends(
                    ("900000302", "Withholding Tax", "20270113", "-15.00", "SPY"))))
                self.assertEqual(self.dividends_status()["state"], "set-aside")
                self.assertEqual(self.dividends_file.read_bytes(), kept + damage, "never appended to")
                self.assertEqual(self.status()["state"], "read")
                costs_status = Path(str(self.dir / "costs.jsonl") + flex.STATUS_SUFFIX)
                self.assertEqual(json.loads(costs_status.read_text())["state"], "read")
                self.dividends_file.write_bytes(kept)

    def assert_dividends_alone_set_aside(self, statement, *said):
        kept = self.dividends_file.read_bytes() if self.dividends_file.exists() else None
        self.assertFalse(self.read_dividends(statement))
        status = self.dividends_status()
        self.assertEqual(status["state"], "set-aside")
        for text in said:
            self.assertIn(text, status["reason"])
        self.assertEqual(self.dividends_file.read_bytes() if self.dividends_file.exists() else None, kept)
        self.assertEqual(self.status()["state"], "read")
        costs_status = Path(str(self.dir / "costs.jsonl") + flex.STATUS_SUFFIX)
        self.assertEqual(json.loads(costs_status.read_text())["state"], "read")

    def test_an_underflowing_dividend_restatement_is_never_appended_to(self):
        dividends = fixture("dividends.jsonl").decode()
        self.dividends_file.write_text(dividends.replace('"cash_amount":90.0', '"cash_amount":1e-400'))
        self.assert_dividends_alone_set_aside(fixture("statement.xml"), "line 3 is not a dividend")

    def test_a_field_written_twice_in_the_dividends_file_sets_the_dividends_aside_alone(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        good = self.dividends_file.read_text()
        later = self.with_dividends(("900000302", "Withholding Tax", "20270113", "-15.00", "SPY"))
        for name, line in damaged_lines(good.rstrip("\n"), '"cash_amount":100.0', "5.0"):
            with self.subTest(name):
                self.dividends_file.write_text(line + "\n")
                self.assert_dividends_alone_set_aside(later, "line 1 is not a dividend")

    def test_a_dividends_line_holding_half_a_surrogate_pair_is_never_appended_to(self):
        statement = self.with_dividends(("900000301", "Dividends", "20270113", "100.00", "SPY"))
        self.assertTrue(self.read_dividends(statement))
        good = self.dividends_file.read_text()
        for half in HALF_PAIRS:
            with self.subTest(half):
                self.dividends_file.write_text(good.replace("SPY", "SPY" + half))
                self.assert_dividends_alone_set_aside(statement, "line 1 is not a dividend")
        for escaped, text in WHOLE_TEXT:
            with self.subTest(escaped):
                self.dividends_file.write_text(good.replace("SPY", "SPY" + escaped))
                (record,) = flex.read_dividends(str(self.dividends_file)).values()
                self.assertEqual(record["payload"]["symbol"], "SPY" + text)

    # Amounts the file's JSON number cannot hold exactly: one that underflows to 0, one that a float makes the same
    # as 1.005, and one with more places than a float carries.
    INEXACT_AMOUNTS = ("1e-400", "1.0049999999999999", "1234567890.12345678901")

    def test_a_refused_dividend_restatement_leaving_the_window_is_a_gap_until_read_exactly(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        original = self.dividends_file.read_bytes()
        self.assert_dividends_alone_set_aside(
            self.with_dividends(("900000103", "Dividends", "20270113", "1e-400", "SPY")),
            "900000103", "recorded: dividend SPY 12.34 USD")
        self.assertFalse(self.read_dividends(self.empty_statement("20270114", "20270116")))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")
        self.assertIn("20270113", self.dividends_status()["reason"])
        self.assertEqual(self.coverage(self.dividends_file),
                         {"from_date": "20270112", "covered_to": "20270112"})
        xml = self.with_dividends(("900000103", "Dividends", "20270113", "12.35", "SPY"))
        self.assertTrue(self.read_dividends(xml))
        self.assertEqual(self.dividends_status()["restated"], 1)
        corrected = self.dividends_file.read_bytes()
        self.assertTrue(corrected.startswith(original))
        correction, = corrected[len(original):].splitlines()
        record = json.loads(correction)
        self.assertEqual((record["id"], record["payload"]["cash_amount"]), ("ibkr-flex:900000103:restated:1", 12.35))
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270114")
        self.assertTrue(self.read_dividends(xml))
        self.assertEqual(self.dividends_file.read_bytes(), corrected)
        self.assertEqual(self.latest_total(self.dividends()), Decimal("12.35"))

    def test_a_stale_statement_with_an_inexact_dividend_correction_holds_dividend_coverage(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        original = self.dividends_file.read_bytes()
        xml = self.statement().replace(b'amount="12.34"', b'amount="1e-400"')
        self.assertFalse(self.read_dividends(xml, now=datetime(2027, 1, 21, 12, tzinfo=timezone.utc)))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")
        self.assertIn("ends on 20270115", self.dividends_status()["reason"])
        self.assertEqual(self.dividends_file.read_bytes(), original)
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270112")

    def test_a_stale_statement_removes_coverage_when_reduced_coverage_cannot_be_saved(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        ledgers = (self.dir / flex.COSTS_NAME, self.dividends_file)
        original = {path: path.read_bytes() for path in ledgers}
        for path in ledgers:
            self.assertEqual(self.coverage(path)["covered_to"], "20270114")
            Path(str(path) + flex.COVERAGE_SUFFIX + ".tmp").mkdir()
        xml = self.statement().replace(b'amount="-10"', b'amount="1e-400"')
        xml = xml.replace(b'amount="12.34"', b'amount="1e-400"')
        self.assertFalse(self.read_dividends(xml, now=datetime(2027, 1, 21, 12, tzinfo=timezone.utc)))
        self.assertEqual(self.status()["state"], "coverage-gap")
        for path in ledgers:
            with self.subTest(ledger=path.name):
                status = json.loads(Path(str(path) + flex.STATUS_SUFFIX).read_text())
                self.assertEqual(status["state"], "set-aside")
                self.assertIn("ends on 20270115", status["reason"])
                self.assertIn("could not save coverage before 20270113", status["reason"])
                self.assertIsNone(self.coverage(path))
                self.assertEqual(path.read_bytes(), original[path])

    def assert_late_start_gap(self, xml, covered_to, required_start):
        ledgers = (self.dir / flex.COSTS_NAME, self.dividends_file)
        original = {path: path.read_bytes() for path in ledgers}
        self.assertFalse(self.read_dividends(xml, now=datetime(2027, 1, 20, 12, tzinfo=timezone.utc)))
        for path in ledgers:
            with self.subTest(ledger=path.name):
                status = json.loads(Path(str(path) + flex.STATUS_SUFFIX).read_text())
                self.assertEqual(status["state"], "coverage-gap")
                self.assertIn("starts on 20270116", status["reason"])
                self.assertEqual(path.read_bytes(), original[path])
                self.assertEqual(self.coverage(path)["covered_to"], covered_to)
                self.assertIn("reach back to " + required_start, status["reason"])

    def test_a_late_starting_statement_with_an_earlier_correction_holds_coverage(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        # The parser permits postings before fromDate. Both corrections are dated January 13.
        xml = self.statement(period=("20270116", "20270119"))
        xml = xml.replace(b'amount="-10"', b'amount="-11"').replace(b'amount="12.34"', b'amount="12.35"')
        self.assert_late_start_gap(xml, "20270112", "20270113")

    def test_a_late_starting_statement_with_only_later_postings_keeps_coverage(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = self.statement(period=("20270116", "20270119")).replace(b'20270113"', b'20270119"')
        self.assert_late_start_gap(xml, "20270114", "20270115")

    def test_a_discarded_dividend_restatement_before_a_refused_withholding_must_be_reread(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = self.with_dividends(("900000301:restated:1", "Withholding Tax", "20270114", "-2", "SPY"),
                                  ("900000103", "Dividends", "20270113", "15", "SPY"))
        self.assert_dividends_alone_set_aside(xml, "900000301:restated:1")
        self.assertFalse(self.read_dividends(self.empty_statement("20270114", "20270116")))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")
        self.assertTrue(self.read_dividends(xml.replace(b":restated:1", b"")))
        self.assertEqual(self.latest_total(self.dividends()), Decimal("13"))

    def test_a_repeated_refusal_keeps_the_held_bound_and_writes_nothing(self):
        kept = self.engine_files()
        costs = self.dir / flex.COSTS_NAME
        for ledger, status_of, ident, amount, kind, symbol in (
                (costs, lambda: self.costs_status_at(costs), "900000107", "-10", "Other Fees", ""),
                (self.dividends_file, self.dividends_status, "900000103", "12.34", "Dividends", "SPY")):
            with self.subTest(ledger=ledger.name):
                self.reset(kept)
                original = fixture("statement.xml")
                self.assertTrue(self.read_dividends(original))
                self.assertEqual(self.coverage(ledger)["covered_to"], "20270114")
                before = ledger.read_bytes()
                correction = original.replace('amount="{}" transactionID="{}"'.format(amount, ident).encode(),
                                              'amount="1e-400" transactionID="{}"'.format(ident).encode())
                # Only Jan 14 is pending here. A later refusal cannot advance a hold (ADR 0019, 2027-01-01).
                later = self.with_dividends(("900000320", kind, "20270114", "1e-400", symbol))
                for xml, refused in ((correction, ident), (correction, ident), (later, "900000320")):
                    self.assertFalse(self.read_dividends(xml))
                    status = status_of()
                    self.assertEqual(status["state"], "set-aside")
                    self.assertIn(refused, status["reason"])
                    self.assertIn("exactly", status["reason"])
                    self.assertEqual(ledger.read_bytes(), before)
                    self.assertEqual(self.coverage(ledger)["covered_to"], "20270112")

    def test_a_recorded_withholding_restated_without_a_symbol_is_refused_and_held(self):
        kept = self.engine_files()
        recorded = ("900000302", "Withholding Tax", "20270113", "-15.00", "SPY")
        # The discarded correction's own New York day determines the hold (ADR 0019, 2027-01-01).
        for amount, day, covered_to, reason in (
                ("-2.50", "20270112", "20270111", "write (a symbol"),
                ("0", "20270112", "20270111", "write (a symbol"),
                ("-1e-400", "20270112", "20270111", "write exactly as a JSON number"),
                ("-15.00", "20270113", "20270112", "write (a symbol"),
                ("-2.50", "20270114", "20270113", "write (a symbol")):
            with self.subTest(amount=amount, day=day):
                self.reset(kept)
                self.assertTrue(self.read_dividends(self.with_dividends(recorded)))
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270114")
                xml = self.with_dividends(("900000302", "Withholding Tax", day, amount, ""))
                self.assert_dividends_alone_set_aside(xml, "900000302", "on symbol ''", reason,
                                                      "recorded: withholding-tax SPY -15.0 USD")
                self.assertNotIn("unattributed", self.dividends_status())
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], covered_to)

    def test_an_inexact_amount_is_refused_even_without_a_symbol(self):
        for kind in ("Dividends", "Withholding Tax"):
            with self.subTest(kind=kind):
                self.assertTrue(self.read_dividends(fixture("statement.xml")))
                xml = self.with_dividends(("900000301", kind, "20270114", "-1e-400", ""))
                self.assert_dividends_alone_set_aside(xml, "900000301", "exactly")
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270113")

    def test_a_failed_dividend_coverage_rollback_cannot_leave_the_old_period_authoritative(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        tmp = Path(str(self.dividends_file) + flex.COVERAGE_SUFFIX + ".tmp")
        tmp.mkdir()
        xml = self.with_dividends(("900000103", "Dividends", "20270113", "1e-400", "SPY"))
        self.assert_dividends_alone_set_aside(xml, "900000103", "exactly", "coverage")
        tmp.rmdir()
        self.assertFalse(self.read_dividends(self.empty_statement("20270114", "20270116")))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")
        self.assertIsNone(self.coverage(self.dividends_file))

    def test_a_late_withholding_on_the_last_covered_day_holds_back_only_dividends(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = self.with_dividends(("900000301", "Withholding Tax", "20270114;230000", "-1e-400", "SPY"))
        self.assert_dividends_alone_set_aside(xml, "900000301", "exactly")
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270113")
        self.assertEqual(self.coverage(self.dir / flex.COSTS_NAME)["covered_to"], "20270114")

    def test_a_refused_new_dividend_after_coverage_never_advances_it(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = self.with_dividends(("900000301", "Dividends", "20270116", "1e-400", "SPY")).replace(
            b'toDate="20270115"', b'toDate="20270117"')
        self.assert_dividends_alone_set_aside(xml, "900000301", "exactly")
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270114")
        with self.assertRaises(flex.StatementRefused) as caught:
            flex.new_dividends(flex.parse_statement(xml, ACCOUNT), {}, datetime(2027, 1, 12, tzinfo=flex.NEW_YORK))
        self.assertIsInstance(caught.exception, flex.AmountRefused)
        self.assertIn("900000301", str(caught.exception))

    def test_a_dividend_the_file_cannot_hold_exactly_sets_the_dividends_aside_alone(self):
        for ibkr_type in ("Dividends", "Withholding Tax"):
            for amount in self.INEXACT_AMOUNTS:
                if ibkr_type == "Withholding Tax":
                    amount = "-" + amount
                with self.subTest(ibkr_type=ibkr_type, amount=amount):
                    self.assert_dividends_alone_set_aside(
                        self.with_dividends(("900000301", ibkr_type, "20270113", amount, "SPY")),
                        "900000301", str(Decimal(amount)), "exactly")
                    self.assertFalse(self.dividends_file.exists())
                    self.assertIsNone(self.coverage(self.dividends_file))

    def test_a_dividend_restated_to_an_amount_the_file_cannot_hold_exactly_sets_the_dividends_aside_alone(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        for amount in self.INEXACT_AMOUNTS:
            with self.subTest(amount):
                self.assert_dividends_alone_set_aside(
                    self.with_dividends(("900000301", "Dividends", "20270113", amount, "SPY")),
                    "900000301", str(Decimal(amount)), "exactly", "recorded: dividend SPY 100.0 USD")
        self.assertEqual(len(self.dividends()), 1, "nothing written")

    def test_a_dividend_restated_from_1_005_to_1_0049999999999999_is_never_read_as_unchanged(self):
        for amount in ("100.00", "1.005"):
            self.assertTrue(self.read_dividends(self.with_dividends(
                ("900000301", "Dividends", "20270113", amount, "SPY"))), self.out.getvalue())
        self.assertEqual(len(self.dividends()), 2)
        self.assert_dividends_alone_set_aside(
            self.with_dividends(("900000301", "Dividends", "20270113", "1.0049999999999999", "SPY")),
            "900000301", "1.0049999999999999", "recorded: dividend SPY 1.005 USD")
        self.assertNotIn(", now ", self.dividends_status()["reason"], "never the rounded figure as IBKR's")
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "1.0050", "SPY"))), "the same value in other digits is unchanged")
        self.assertEqual(len(self.dividends()), 2)
        self.assertEqual(self.dividends_status().get("restated", 0), 0)

    def test_a_malformed_dividend_or_withholding_holds_only_its_ledger_across_readings(self):
        for kind, amount in (("Dividends", "Infinity"), ("Withholding Tax", " 0"), ("Dividends", "")):
            with self.subTest(kind=kind, amount=amount):
                self.assertTrue(self.read_dividends(fixture("statement.xml")))
                before = self.dividends_file.read_bytes()
                costs_coverage = self.coverage(self.dir / flex.COSTS_NAME)
                xml = self.with_dividends(("900000301", kind, "20270114;230000", amount, "SPY"),
                                          ("900000103", "Dividends", "20270113", "12.34", "SPY"))
                self.assertFalse(self.read_dividends(xml))
                self.assertEqual(self.status()["state"], "set-aside")
                self.assertEqual(self.dividends_file.read_bytes(), before)
                self.assertEqual(self.coverage(self.dir / flex.COSTS_NAME), costs_coverage)
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270113")
                self.assertFalse(self.read_dividends(self.empty_statement("20270115", "20270116")))
                self.assertEqual(self.dividends_status()["state"], "coverage-gap")

    def test_a_malformed_row_of_unknown_type_holds_costs_and_dividends_coverage(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = self.statement(("900000301", "20270113;230000", "bad", "USD", "Other Fees "))
        self.assertFalse(self.read_dividends(xml))
        self.assertIn("900000301", self.status()["reason"])
        for ledger in (self.dir / flex.COSTS_NAME, self.dividends_file):
            with self.subTest(ledger=ledger.name):
                self.assertEqual(self.coverage(ledger)["covered_to"], "20270112")

    def test_a_malformed_row_with_a_recorded_cost_id_holds_cost_coverage_whatever_its_type(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = fixture("statement.xml").replace(b'type="Other Fees"', b'type="Dividends"')
        self.assertFalse(self.read_dividends(xml.replace(b'amount="-10"', b'amount="bad"')))
        self.assertIn("900000107", self.status()["reason"])
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270112")
        self.assertEqual(self.coverage(self.dir / flex.COSTS_NAME)["covered_to"], "20270112")

    def test_a_malformed_fee_with_a_recorded_dividend_id_holds_dividend_coverage(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = self.with_dividends(("900000103", "Other Fees", "20270113", "bad", "SPY"))
        self.assertFalse(self.read_dividends(xml))
        self.assertIn("900000103", self.status()["reason"])
        self.assertEqual(self.coverage(self.dir / flex.COSTS_NAME)["covered_to"], "20270112")
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270112")

    def test_a_parse_refusal_holds_each_ledger_before_its_first_discarded_posting(self):
        self.assertTrue(self.read_dividends(fixture("statement.xml")))
        xml = self.with_dividends(("900000301", "Withholding Tax", "20270114", "NaN", "SPY"),
                                  ("900000302", "Dividends", "20270112", "10", "SPY"),
                                  ("900000303", "Dividends", "20270113", "bad", "SPY"))
        self.assertFalse(self.read_dividends(xml.replace(b'amount="-10"', b'amount="-11"')))
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270111")
        self.assertEqual(self.coverage(self.dir / flex.COSTS_NAME)["covered_to"], "20270112")

    def test_a_dividend_amount_that_is_not_finite_refuses_the_statement(self):
        for amount in ("NaN", "Infinity", "sNaN"):
            with self.subTest(amount):
                with self.assertRaisesRegex(flex.StatementRefused, "900000301.*not (finite|a number)"):
                    flex.parse_statement(self.with_dividends(("900000301", "Dividends", "20270113", amount, "SPY")),
                                         ACCOUNT)

    def test_a_dividend_whose_id_reads_as_a_restatement_sets_the_dividends_aside_alone(self):
        for ibkr_type, amount in (("Dividends", "100.00"), ("Withholding Tax", "-15.00")):
            with self.subTest(ibkr_type):
                self.assert_dividends_alone_set_aside(
                    self.with_dividends(("900000301:restated:1", ibkr_type, "20270113", amount, "SPY")),
                    "900000301:restated:1", "not a dividend this reader can write", "restatement")
                self.assertFalse(self.dividends_file.exists())

    def test_a_dividends_line_whose_transaction_id_reads_as_a_restatement_is_never_appended_to(self):
        statement = self.with_dividends(("900000301", "Dividends", "20270113", "100.00", "SPY"))
        self.assertTrue(self.read_dividends(statement))
        self.dividends_file.write_text(self.dividends_file.read_text().replace("900000301", "900000301:restated:1"))
        self.assert_dividends_alone_set_aside(statement, "line 1 is not a dividend")

    def test_with_the_cash_reading_refused_the_dividends_are_set_aside_with_it(self):
        self.assertFalse(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY")).replace(
                b'accountId="DU0000001"', b'accountId="DU0000999"')))
        self.assertNotEqual(self.status()["state"], "read")
        self.assertEqual(self.dividends_status()["state"], "set-aside")
        self.assertFalse(self.dividends_file.exists())

    def test_a_withholding_without_a_symbol_is_named_unattributed_and_the_rest_written(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"),
            ("900000305", "Withholding Tax", "20270113", "-0.40", ""))), self.out.getvalue())
        self.assertEqual([r["id"] for r in self.dividends()], ["ibkr-flex:900000301"])
        self.assertEqual(self.dividends_status()["state"], "read")
        self.assertEqual(self.dividends_status()["unattributed"], ["900000305"])
        self.assertIn("900000305", self.out.getvalue())
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"),
            ("900000305", "Withholding Tax", "20270113", "-0.40", ""))))
        self.assertEqual(len(self.dividends()), 1, "never written on a later reading either")

    def test_a_dividend_without_a_symbol_sets_the_dividends_aside_and_holds_coverage_back(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        kept = self.dividends_file.read_bytes()
        coverage = Path(str(self.dividends_file) + flex.COVERAGE_SUFFIX)
        kept_coverage = coverage.read_bytes()
        for kind in ("Dividends", "Payment In Lieu Of Dividends"):
            with self.subTest(kind=kind):
                coverage.write_bytes(kept_coverage)  # each kind must hold coverage back itself
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270114")
                self.assertFalse(self.read_dividends(self.with_dividends(
                    ("900000301", "Dividends", "20270113", "100.00", "SPY"),
                    ("900000307", kind, "20270114", "12.00", ""))), self.out.getvalue())
                self.assertEqual(self.dividends_status()["state"], "set-aside")
                self.assertIn("900000307", self.dividends_status()["reason"])
                self.assertIn("names no symbol", self.dividends_status()["reason"])
                self.assertEqual(self.dividends_file.read_bytes(), kept, "nothing written")
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270113")
                self.assertEqual(self.status()["state"], "read", "the transfers are still recorded")

    def test_a_dividend_the_file_cannot_take_sets_the_dividends_aside_and_holds_coverage_back(self):
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))))
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270114")
        kept = self.dividends_file.read_bytes()
        full = unittest.mock.patch.object(flex, "_append", side_effect=OSError(errno.ENOSPC, "No space left"))
        with full:
            self.assertFalse(self.read_dividends(self.with_dividends(
                ("900000301", "Dividends", "20270113", "100.00", "SPY"),
                ("900000308", "Dividends", "20270114", "12.00", "SPY"))), self.out.getvalue())
        self.assertEqual(self.dividends_status()["state"], "set-aside")
        self.assertIn("No space left", self.dividends_status()["reason"])
        self.assertEqual(self.dividends_file.read_bytes(), kept, "nothing written")
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270113", "the dividend is read again")
        self.assertEqual(self.status()["state"], "read", "the transfers are still recorded")

    def test_a_failed_running_status_holds_dividend_coverage_back(self):
        self.seed_dividends()
        xml = self.with_dividends(("900000308", "Dividends", "20270113", "12.00", "SPY"),
                                  ("900000310:restated:1", "Withholding Tax", "20270114", "-1.80", "SPY"))
        with self.fail_running_status(self.dividends_file):
            self.assert_dividends_alone_set_aside(xml, "running status failed")
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270112")
        self.assertFalse(self.read_dividends(self.empty_statement("20270114", "20270116")))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")
        self.assertIn("20270113", self.dividends_status()["reason"])

    def assert_dividends_need_approval_day(self):
        self.assertFalse(Path(str(self.dividends_file) + flex.COVERAGE_SUFFIX).exists())
        self.assertFalse(self.read_dividends(self.empty_statement("20270114", "20270116")))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")
        self.assertIn("20270112", self.dividends_status()["reason"])

    def test_a_dividends_file_with_bad_utf8_removes_coverage(self):
        kept = self.seed_dividends()
        xml = self.with_dividends(("900000308", "Dividends", "20270113", "12.00", "SPY"))
        self.dividends_file.write_bytes(b"\xff\xfe\n")
        self.assert_dividends_alone_set_aside(xml, "UTF-8", "coverage removed")
        self.dividends_file.write_bytes(kept)
        self.assert_dividends_need_approval_day()

    def test_a_dividends_file_read_error_removes_coverage(self):
        self.seed_dividends()
        xml = self.with_dividends(("900000308", "Dividends", "20270113", "12.00", "SPY"))
        with unittest.mock.patch.object(flex, "read_dividends", side_effect=OSError("dividends read failed")):
            self.assert_dividends_alone_set_aside(xml, "dividends read failed", "coverage removed")
        self.assert_dividends_need_approval_day()

    def assert_unreadable_ledger_removes_coverage(self, ledger, xml):
        """Fail just this ledger read after coverage was saved."""
        self.assertEqual(self.coverage(ledger)["covered_to"], "20270114")
        reader = "read_dividends" if ledger == self.dividends_file else "read_costs"
        before = ledger.read_bytes()
        status_path = Path(str(ledger) + flex.STATUS_SUFFIX)
        with unittest.mock.patch.object(flex, reader, side_effect=OSError("ledger read failed")):
            self.assertFalse(self.read_dividends(xml))
        status = json.loads(status_path.read_text())
        self.assertEqual(status["state"], "set-aside")
        self.assertIn("ledger read failed", status["reason"])
        self.assertIn("coverage removed", status["reason"])
        self.assertIsNone(self.coverage(ledger))
        self.assertEqual(ledger.read_bytes(), before)

    def assert_next_window_needs_approval_day(self, ledger):
        self.assertFalse(self.read_dividends(self.empty_statement("20270114", "20270116")))
        gap = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertEqual(gap["state"], "coverage-gap")
        self.assertIn("20270112", gap["reason"])

    def test_unreadable_ledger_cannot_skip_a_correction_as_a_new_posting(self):
        kept = self.engine_files()
        costs = self.dir / flex.COSTS_NAME
        for kind, amount, symbol, day, revised, new_symbol in (
                ("Other Fees", "-2", "", "20270113", "0", ""),
                ("Dividends", "12", "SPY", "20270113", "0", "SPY"),
                ("Other Fees", "-2", "", "20270111", "-2", ""),
                ("Dividends", "12", "SPY", "20270111", "12", "SPY"),
                ("Withholding Tax", "-1", "SPY", "20270113", "-1", "")):
            with self.subTest(kind=kind, day=day, revised=revised):
                self.reset(kept)
                original = self.with_dividends(("900000301", kind, "20270113", amount, symbol))
                self.assertTrue(self.read_dividends(original))
                ledger, other = (costs, self.dividends_file) if kind == "Other Fees" else (self.dividends_file, costs)
                correction = self.with_dividends(("900000301", kind, day, revised, new_symbol))
                correction = correction.replace(b'fromDate="20270112"', b'fromDate="20270111"')
                self.assert_unreadable_ledger_removes_coverage(ledger, correction)
                self.assertEqual(self.status()["state"], "read")
                self.assertEqual(json.loads(Path(str(other) + flex.STATUS_SUFFIX).read_text())["state"], "read")
                self.assertEqual(self.coverage(other)["covered_to"], "20270114")
                self.assert_next_window_needs_approval_day(ledger)

    def test_unreadable_ledger_with_a_recorded_id_on_a_malformed_row_of_the_other_type(self):
        kept = self.engine_files()
        costs = self.dir / flex.COSTS_NAME
        for ledger, other, original, changed in (
                (costs, self.dividends_file, "Other Fees", "Dividends"),
                (self.dividends_file, costs, "Dividends", "Other Fees")):
            for day in ("20270113", "bad"):
                with self.subTest(ledger=ledger.name, day=day):
                    self.reset(kept)
                    self.assertTrue(self.read_dividends(self.with_dividends(
                        ("900000301", original, "20270113", "2", "SPY"))))
                    xml = self.with_dividends(("900000301", changed, day, "bad", "SPY"))
                    self.assert_unreadable_ledger_removes_coverage(ledger, xml)
                    self.assertIn("900000301", self.status()["reason"])
                    # The stated type still affects the other step (reconciliation manual, "Coverage after a refusal").
                    if day == "bad":
                        self.assertIsNone(self.coverage(other))
                    else:
                        self.assertEqual(self.coverage(other)["covered_to"], "20270112")
                    self.assert_next_window_needs_approval_day(ledger)

    def seed_early_holds(self):
        """Both recorded postings move to Jan 11 with amounts the reader cannot store."""
        original = fixture("statement.xml")
        self.assertTrue(self.read_dividends(original))
        correction = original.replace(b'20270113" amount="-10"', b'20270111" amount="1e-400"')
        correction = correction.replace(b'20270113" amount="12.34"', b'20270111" amount="1e-400"')
        self.assertFalse(self.read_dividends(correction))
        ledgers = (self.dir / flex.COSTS_NAME, self.dividends_file)
        for ledger in ledgers:
            self.assertEqual(self.coverage(ledger)["covered_to"], "20270110")
        return ledgers

    def coverage_bytes(self, ledger):
        return Path(str(ledger) + flex.COVERAGE_SUFFIX).read_bytes()

    def assert_early_coverage_kept(self, ledger, before, reason):
        status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertEqual(status["state"], "set-aside")
        self.assertIn(reason, status["reason"])
        self.assertIn("(coverage kept: the next reading must reach back to 20270111, before the first run's "
                      "approval day)", status["reason"])
        self.assertEqual(self.coverage_bytes(ledger), before)

    def assert_jan_11_gap(self, ledger, records, coverage):
        status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
        self.assertEqual(status["state"], "coverage-gap")
        self.assertIn("reach back to 20270111", status["reason"])
        self.assertEqual(ledger.read_bytes(), records)
        self.assertEqual(self.coverage_bytes(ledger), coverage)

    def test_an_approval_with_no_new_york_day_removes_coverage_when_the_ledger_cannot_be_read(self):
        # An approval read_chain accepts but whose New York day is before the
        # first representable date cannot show a bound earlier than it, so the
        # coverage is removed as with no early hold (ADR 0019, "Note (2027-01-01):
        # a discarded cost or dividend batch holds coverage back"), never a crash.
        costs, _ = self.seed_early_holds()
        coverage_path = str(costs) + flex.COVERAGE_SUFFIX

        def unreadable(_path):
            raise OSError("read failed")

        earliest = datetime(1, 1, 1, 1, 0, tzinfo=timezone.utc)
        with self.assertRaises(flex.StatementRefused) as refused:
            flex._read_ledger_and_coverage(unreadable, str(costs), coverage_path, earliest)
        self.assertIn("coverage removed", str(refused.exception))
        self.assertNotIn("coverage kept", str(refused.exception))
        self.assertFalse(Path(coverage_path).exists())

    def test_unreadable_ledgers_keep_a_hold_before_the_approval_day(self):
        kept = self.engine_files()
        costs = self.dir / flex.COSTS_NAME
        for ledger, other, reader in ((costs, self.dividends_file, "read_costs"),
                                      (self.dividends_file, costs, "read_dividends")):
            for reason, damage in (("read failed", None), ("UTF-8", b"\xff\n"),
                                   ("does not end with a whole line", b"{"), ("as this reader writes it", b"{}\n")):
                with self.subTest(ledger=ledger.name, reason=reason):
                    self.reset(kept)
                    self.seed_early_holds()
                    coverage = self.coverage_bytes(ledger)
                    good = ledger.read_bytes()
                    if damage is None:
                        failure = unittest.mock.patch.object(flex, reader, side_effect=OSError(reason))
                    else:
                        ledger.write_bytes(good + damage)
                        failure = nullcontext()
                    before = ledger.read_bytes()
                    with failure:
                        self.assertFalse(self.read_dividends(self.empty_statement("20270111", "20270115")))
                    self.assertEqual(ledger.read_bytes(), before)
                    self.assert_early_coverage_kept(ledger, coverage, reason)
                    self.assertEqual(json.loads(Path(str(other) + flex.STATUS_SUFFIX).read_text())["state"], "read")
                    self.assertEqual(self.coverage(other)["covered_to"], "20270114")

                    ledger.write_bytes(good)
                    self.assertFalse(self.read_dividends(self.empty_statement("20270112", "20270115")))
                    self.assert_jan_11_gap(ledger, good, coverage)

    def test_a_reading_ending_before_the_approval_day_keeps_its_bound_when_the_ledger_cannot_be_read(self):
        now = datetime(2027, 1, 12, 21, 30, tzinfo=flex.NEW_YORK)
        self.assertTrue(self.read_dividends(self.empty_statement("20270108", "20270111"), now=now))
        costs = self.dir / flex.COSTS_NAME
        self.assertEqual(self.coverage(costs)["covered_to"], "20270110")
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270110")
        ledgers = (costs, self.dividends_file)
        before = {p: self.coverage_bytes(p) for p in ledgers}
        for ledger in ledgers:
            ledger.write_bytes(b"\xff\n")
        self.assertFalse(self.read_dividends(self.empty_statement("20270111", "20270115")))
        for ledger in ledgers:
            with self.subTest(ledger=ledger.name):
                self.assertEqual(ledger.read_bytes(), b"\xff\n")
                self.assert_early_coverage_kept(ledger, before[ledger], "UTF-8")
            ledger.write_bytes(b"")
        self.assertFalse(self.read_dividends(self.empty_statement("20270112", "20270115")))
        for ledger in ledgers:
            self.assert_jan_11_gap(ledger, b"", before[ledger])

    def test_a_kept_early_hold_refuses_a_late_window(self):
        ledgers = self.seed_early_holds()
        records = {p: p.read_bytes() for p in ledgers}
        coverage = {p: self.coverage_bytes(p) for p in ledgers}
        with unittest.mock.patch.object(flex, "read_costs", side_effect=OSError("costs read failed")), \
                unittest.mock.patch.object(flex, "read_dividends", side_effect=OSError("dividends read failed")):
            self.assertFalse(self.read_dividends(fixture("statement.xml")))

        # Both ledgers are readable again. No out-of-period correction can move the required start earlier.
        self.assertFalse(self.read_dividends(self.empty_statement("20270112", "20270115")))
        for ledger in ledgers:
            self.assert_jan_11_gap(ledger, records[ledger], coverage[ledger])

    def test_repeated_and_mixed_unreadable_readings_keep_an_early_hold_byte_for_byte(self):
        costs, dividends = self.seed_early_holds()
        dividend_path = Path(str(dividends) + flex.COVERAGE_SUFFIX)
        cost_before, dividend_before = self.coverage_bytes(costs), self.coverage_bytes(dividends)
        costs.write_bytes(b"\xff\n")
        dividends.write_bytes(b"\xff\n")
        # Even a malformed row with a known day cannot reduce coverage without a readable ledger.
        xml = self.with_dividends(("900000301", "Other Fees", "20270109", "bad", ""),
                                  ("900000302", "Dividends", "20270109", "bad", "SPY"))
        for _ in range(2):
            self.assertFalse(self.read_dividends(xml))
            self.assert_early_coverage_kept(costs, cost_before, "UTF-8")
            self.assert_early_coverage_kept(dividends, dividend_before, "UTF-8")

        dividend_path.write_bytes(b"\xff\n")
        self.assertFalse(self.read_dividends(xml))
        self.assert_early_coverage_kept(costs, cost_before, "UTF-8")
        status = self.dividends_status()
        self.assertEqual(status["state"], "set-aside")
        self.assertIn("coverage file", status["reason"])
        self.assertIn("coverage removed", status["reason"])
        self.assertFalse(dividend_path.exists())

    def test_a_kept_early_hold_cannot_see_a_correction_newly_moved_before_it(self):
        costs, dividends = self.seed_early_holds()
        ledgers = (costs, dividends)
        records = {p: p.read_bytes() for p in ledgers}
        coverage = {p: self.coverage_bytes(p) for p in ledgers}
        for ledger in ledgers:
            # The valid prefix includes the ID, but a bad final record rules out using any of it.
            ledger.write_bytes(records[ledger] + b"{}\n")
        moved = self.with_dividends(("900000103", "Dividends", "20270109", "9", "SPY"))
        moved = moved.replace(b'20270113" amount="-10"', b'20270109" amount="-9"')
        moved = moved.replace(b'fromDate="20270112"', b'fromDate="20270109"')
        self.assertFalse(self.read_dividends(moved))
        for ledger in ledgers:
            self.assertEqual(self.coverage(ledger), {"from_date": "20270112", "covered_to": "20270110"})
            self.assert_early_coverage_kept(ledger, coverage[ledger], "as this reader writes it")
            self.assertEqual(ledger.read_bytes(), records[ledger] + b"{}\n")
            ledger.write_bytes(records[ledger])

        # The period check cannot recover a correction moved before the required start (ADR 0019,
        # "Note (2027-01-01): a discarded cost or dividend batch holds coverage back").
        self.assertTrue(self.read_dividends(self.empty_statement("20270111", "20270115")))
        for ledger in ledgers:
            self.assertEqual(ledger.read_bytes(), records[ledger])
            self.assertEqual(self.coverage(ledger)["covered_to"], "20270114")
        self.assertEqual(flex.read_costs(costs)["ibkr-flex:900000107"]["payload"]["amount"], -10)
        self.assertEqual(flex.read_dividends(dividends)["ibkr-flex:900000103"]["payload"]["cash_amount"], 12.34)

    def test_an_unreadable_ledger_removes_coverage_reaching_back_to_the_approval_day_or_later(self):
        # Still Jan 12 in New York. Using the UTC approval date would wrongly keep the equality case.
        self.chain("2027-01-13T02:00:00Z", ())
        kept = self.engine_files()
        for last, covered_to, day in (("20270112", "20270111", 13), ("20270115", "20270114", 16)):
            with self.subTest(covered_to=covered_to):
                self.reset(kept)
                now = datetime(2027, 1, day, 12, tzinfo=flex.NEW_YORK)
                self.assertTrue(self.read_dividends(self.empty_statement("20270111", last), now=now))
                ledgers = (self.dir / flex.COSTS_NAME, self.dividends_file)
                for ledger in ledgers:
                    self.assertEqual(self.coverage(ledger)["covered_to"], covered_to)
                    ledger.write_bytes(b"\xff\n")
                self.assertFalse(self.read_dividends(self.empty_statement("20270112", "20270115")))
                for ledger in ledgers:
                    with self.subTest(ledger=ledger.name):
                        status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
                        self.assertEqual(status["state"], "set-aside")
                        self.assertIn("UTF-8", status["reason"])
                        self.assertIn("coverage removed", status["reason"])
                        self.assertIsNone(self.coverage(ledger))
                        ledger.write_bytes(b"")
                self.assertFalse(self.read_dividends(self.empty_statement("20270113", "20270115")))
                for ledger in ledgers:
                    gap = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
                    self.assertEqual(gap["state"], "coverage-gap")
                    self.assertIn("20270112", gap["reason"])
                self.assertTrue(self.read_dividends(self.empty_statement("20270112", "20270115")))

    def test_a_transient_coverage_read_error_removes_coverage_and_loses_an_early_hold(self):
        kept = self.engine_files()
        for ledger, reader in ((self.dir / flex.COSTS_NAME, "read_costs"), (self.dividends_file, "read_dividends")):
            with self.subTest(ledger=ledger.name):
                self.reset(kept)
                self.seed_early_holds()
                path = Path(str(ledger) + flex.COVERAGE_SUFFIX)
                attempts = []

                def fail_once(name, *args, **kwargs):
                    if name == str(path):
                        attempts.append(name)
                        if len(attempts) == 1:
                            raise OSError(errno.EIO, "coverage read failed")
                    return open(name, *args, **kwargs)

                with unittest.mock.patch.object(flex, "open", fail_once, create=True), \
                        unittest.mock.patch.object(flex, reader) as read_ledger:
                    self.assertFalse(self.read_dividends(self.empty_statement("20270111", "20270115")))
                self.assertEqual(attempts, [str(path)])
                read_ledger.assert_not_called()
                status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
                self.assertEqual(status["state"], "set-aside")
                self.assertIn("cannot be read: coverage read failed", status["reason"])
                self.assertIn("coverage removed", status["reason"])
                self.assertFalse(path.exists())
                self.assert_next_window_needs_approval_day(ledger)
                self.assertTrue(self.read_dividends(self.empty_statement("20270112", "20270115")))

    def test_a_missing_ledger_beside_early_coverage_is_read_as_an_empty_ledger(self):
        now = datetime(2027, 1, 12, 21, 30, tzinfo=flex.NEW_YORK)
        self.assertTrue(self.read_dividends(self.empty_statement("20270108", "20270111"), now=now))
        ledgers = (self.dir / flex.COSTS_NAME, self.dividends_file)
        # A valid empty CashTransactions section reaches the ledger readers. Only rows is None bypasses them.
        self.assertFalse(self.read_dividends(self.empty_statement("20270112", "20270115")))
        for ledger in ledgers:
            self.assertFalse(ledger.exists())
            self.assertEqual(self.coverage(ledger)["covered_to"], "20270110")
            status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
            self.assertEqual(status["state"], "coverage-gap")
            self.assertIn("20270111", status["reason"])
        self.assertTrue(self.read_dividends(self.empty_statement("20270111", "20270115")))
        for ledger in ledgers:
            self.assertFalse(ledger.exists())
            self.assertEqual(self.coverage(ledger)["covered_to"], "20270114")

    def test_an_unreadable_ledger_with_coverage_already_absent_keeps_the_original_reason(self):
        kept = self.engine_files()
        for ledger in (self.dir / flex.COSTS_NAME, self.dividends_file):
            with self.subTest(ledger=ledger.name):
                self.reset(kept)
                ledger.write_bytes(b"\xff\xfe\n")
                with unittest.mock.patch.object(flex.os, "unlink", wraps=os.unlink) as unlink:
                    self.assertFalse(self.read_dividends(fixture("statement.xml")))
                self.assertEqual(self.status()["state"], "read")
                self.assertEqual(ledger.read_bytes(), b"\xff\xfe\n")
                self.assertIsNone(self.coverage(ledger))
                self.assertNotIn(unittest.mock.call(str(ledger) + flex.COVERAGE_SUFFIX), unlink.call_args_list)
                status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
                self.assertEqual(status["state"], "set-aside")
                self.assertIn("UTF-8", status["reason"])
                self.assertNotIn("could not durably remove stale coverage", status["reason"])
                self.assertNotIn("coverage removed", status["reason"])
                self.assertNotIn("coverage kept", status["reason"])

    def test_unreadable_dividends_coverage_is_removed(self):
        self.seed_dividends()
        xml = self.with_dividends(("900000308", "Dividends", "20270113", "12.00", "SPY"))
        Path(str(self.dividends_file) + flex.COVERAGE_SUFFIX).write_bytes(b"\xff\xfe\n")
        self.assert_dividends_alone_set_aside(xml, "coverage file", "UTF-8", "coverage removed",
                                              "reach back to the first run's approval day")
        self.assertNotIn("put it back from a backup", self.dividends_status()["reason"])
        self.assert_dividends_need_approval_day()

    def assert_bad_file_sets_aside_one_step(self, text, *, coverage):
        """Damage either ledger or its coverage and check the other step still advances."""
        costs = self.dir / flex.COSTS_NAME
        kept = self.engine_files()
        for ledger, other in ((costs, self.dividends_file), (self.dividends_file, costs)):
            with self.subTest(ledger=ledger.name):
                self.reset(kept)
                self.assertTrue(self.read_dividends(fixture("statement.xml")))
                path = Path(str(ledger) + flex.COVERAGE_SUFFIX) if coverage else ledger
                path.write_text(text + "\n")
                before = ledger.read_bytes()
                self.assertFalse(self.read_dividends(self.statement(period=("20270112", "20270116"))))
                self.assertEqual(ledger.read_bytes(), before)
                status = json.loads(Path(str(ledger) + flex.STATUS_SUFFIX).read_text())
                self.assertEqual(status["state"], "set-aside")
                self.assertIn("as this reader writes it", status["reason"])
                self.assertIn("coverage file" if coverage else "line 1", status["reason"])
                self.assertIn("coverage removed", status["reason"])
                self.assertIsNone(self.coverage(ledger))
                self.assertEqual(json.loads(Path(str(other) + flex.STATUS_SUFFIX).read_text())["state"], "read")
                self.assertEqual(self.coverage(other)["covered_to"], "20270115")
        self.reset(kept)

    def test_conflicting_covered_to_dates_are_refused_in_either_order(self):
        for first, last in (("20270112", "20270114"), ("20270114", "20270112")):
            with self.subTest(first=first):
                self.assert_bad_file_sets_aside_one_step(
                    '{"from_date":"20270112","covered_to":"%s","covered_to":"%s"}' % (first, last), coverage=True)

    def test_deeply_nested_json_in_coverage_or_a_ledger_line_is_refused(self):
        for coverage in (True, False):
            with self.subTest(coverage=coverage):
                self.assert_bad_file_sets_aside_one_step("[" * 20000 + "]" * 20000, coverage=coverage)

    def test_json_recursion_error_in_coverage_or_a_ledger_line_is_refused(self):
        loads = json.loads

        def decode(text, **kwargs):
            if text.strip() == "[[42]]":
                return fail_decode()
            return loads(text, **kwargs)

        for coverage in (True, False):
            with self.subTest(coverage=coverage), unittest.mock.patch.object(flex.json, "loads", decode):
                fail_decode = unittest.mock.Mock(side_effect=RecursionError)
                self.assert_bad_file_sets_aside_one_step("[[42]]", coverage=coverage)
                self.assertEqual(fail_decode.call_count, 2, "one decode per step")

    def test_each_coverage_date_must_have_a_following_day(self):
        for field in ("from_date", "covered_to"):
            with self.subTest(field=field):
                dates = {"from_date": "20270112", "covered_to": "20270114"}
                dates[field] = "99991231"
                self.assert_bad_file_sets_aside_one_step(json.dumps(dates), coverage=True)

    def test_without_a_statement_unreadable_ledgers_keep_their_coverage(self):
        self.seed_dividends()
        costs = self.dir / "costs.jsonl"
        for ledger in (costs, self.dividends_file):
            ledger.write_bytes(b"\xff\xfe\n")
        self.assertFalse(self.read_dividends(b"not XML"))
        for ledger in (costs, self.dividends_file):
            self.assertEqual(self.coverage(ledger)["covered_to"], "20270114")

    def seed_dividends(self):
        """Dividends read through Jan 14 with 900000301 recorded; returns the file's bytes."""
        self.assertTrue(self.read_dividends(self.with_dividends(
            ("900000301", "Dividends", "20270113", "100.00", "SPY"))), self.out.getvalue())
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270114")
        return self.dividends_file.read_bytes()

    def assert_dividends_held(self, xml, covered_to, gap_from, *said):
        """A reading of xml sets the dividends aside alone, holds them to covered_to, and a following window from
        gap_from is a coverage gap."""
        self.assert_dividends_alone_set_aside(xml, *said)
        self.assertNotIn("unattributed", self.dividends_status())
        self.assertEqual(self.coverage(self.dividends_file)["covered_to"], covered_to)
        self.assertFalse(self.read_dividends(self.empty_statement(gap_from, "20270116"),
                                             now=datetime(2027, 1, 17, 12, tzinfo=timezone.utc)))
        self.assertEqual(self.dividends_status()["state"], "coverage-gap")

    def test_a_reserved_dividend_or_withholding_id_alone_holds_dividend_coverage_back(self):
        kept = self.engine_files()
        for ibkr_type, amount in (("Dividends", "12.00"), ("Withholding Tax", "-1.80")):
            with self.subTest(ibkr_type):
                self.reset(kept)
                self.seed_dividends()
                self.assert_dividends_held(self.with_dividends(
                    ("900000301", "Dividends", "20270113", "100.00", "SPY"),
                    ("900000310:restated:1", ibkr_type, "20270114", amount, "SPY")), "20270113", "20270115",
                    "900000310:restated:1")

    def test_a_new_row_before_approval_is_skipped_before_checking_for_a_reserved_id(self):
        # The window includes Jan 10, before the Jan 12 approval (ADR 0019, note of 2027-01-01).
        kept = self.engine_files()
        for ibkr_type, amount, symbol in (
                ("Dividends", "0", "SPY"),
                ("Dividends", "12.00", "SPY"),
                ("Withholding Tax", "0", ""),
                ("Withholding Tax", "-1.80", "")):
            with self.subTest(ibkr_type=ibkr_type, amount=amount):
                self.reset(kept)
                self.assertTrue(self.read_dividends(self.empty_statement("20270110", "20270115")))
                before = self.coverage(self.dividends_file)
                xml = self.with_dividends(("X:restated:1", ibkr_type, "20270110", amount, symbol))
                xml = xml.replace(b'fromDate="20270112"', b'fromDate="20270110"')
                self.assertTrue(self.read_dividends(xml), self.out.getvalue())
                status = self.dividends_status()
                self.assertEqual(status["state"], "read")
                self.assertEqual(status["dividends_written"], 0)
                self.assertFalse(self.dividends_file.exists())
                self.assertNotIn("unattributed", status)
                self.assertEqual(self.coverage(self.dividends_file), before)

    def test_a_reserved_id_is_refused_before_the_zero_and_unattributed_skips(self):
        kept = self.engine_files()
        for name, ibkr_type, amount, symbol in (
                ("zero-dividend-mark", "Dividends", "0", "SPY"),
                ("zero-withholding-mark", "Withholding Tax", "0", "SPY"),
                ("unattributed-withholding-mark", "Withholding Tax", "-0.40", ""),
                ("zero-withholding-no-symbol-mark", "Withholding Tax", "0", "")):
            with self.subTest(name):
                self.reset(kept)
                self.seed_dividends()
                xml = self.with_dividends(("900000310:restated:1", ibkr_type, "20270113", amount, symbol))
                self.assert_dividends_held(xml, "20270112", "20270114", "900000310:restated:1",
                                           "transaction ID not holding ':restated:'")
                self.assertIn("reach back to 20270113", self.dividends_status()["reason"])

    def test_a_zero_withholding_without_a_symbol_is_named_on_every_reading(self):
        before = self.seed_dividends()
        xml = self.with_dividends(("900000305", "Withholding Tax", "20270113", "0", ""))
        for reading in (1, 2):
            with self.subTest(reading=reading):
                start = self.out.tell()
                self.assertTrue(self.read_dividends(xml))
                status = self.dividends_status()
                self.assertEqual(status["state"], "read")
                self.assertEqual(status.get("unattributed"), ["900000305"])
                self.assertIn("flex: withholding 900000305 names no symbol, so it is not written; its cash is left "
                              "an unexplained difference (docs/manual/reconciliation.md)",
                              self.out.getvalue()[start:].splitlines())
                self.assertEqual(status["dividends_written"], 0)
                self.assertEqual(self.dividends_file.read_bytes(), before)

    def test_dividend_ids_with_only_part_of_the_reserved_mark_are_written(self):
        xml = self.with_dividends(("restated:7", "Dividends", "20270113", "12.34", "SPY"),
                                  ("T:restated", "Dividends", "20270114", "5.00", "SPY"))
        self.assertTrue(self.read_dividends(xml), self.out.getvalue())
        self.assertEqual([(r["id"], r["payload"]["transaction_id"]) for r in self.dividends()],
                         [("ibkr-flex:restated:7", "restated:7"), ("ibkr-flex:T:restated", "T:restated")])

    def test_partial_marks_allow_the_zero_dividend_and_unattributed_withholding_skips(self):
        # Only the full :restated: marker preempts these skips (ADR 0019, note of 2027-01-01).
        kept = self.engine_files()
        for ident, ibkr_type, amount, symbol, unattributed in (
                ("restated:7", "Dividends", "0", "SPY", None),
                ("T:restated", "Withholding Tax", "0", "", ["T:restated"]),
                ("T:restated", "Withholding Tax", "-0.40", "", ["T:restated"])):
            with self.subTest(ident=ident, amount=amount):
                self.reset(kept)
                before = self.seed_dividends()
                xml = self.with_dividends((ident, ibkr_type, "20270113", amount, symbol))
                self.assertTrue(self.read_dividends(xml), self.out.getvalue())
                status = self.dividends_status()
                self.assertEqual(status["state"], "read")
                self.assertEqual(status["dividends_written"], 0)
                self.assertEqual(status.get("unattributed"), unattributed)
                self.assertEqual(self.dividends_file.read_bytes(), before)
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], "20270114")

    def test_a_new_zero_row_is_skipped_in_each_ledger_and_validated_when_it_becomes_nonzero(self):
        # A new row of amount 0 with an ordinary ID (and a symbol) records nothing (ADR 0019, amended 2026-12-12);
        # the same ID stated nonzero later is a new pending row, checked and held like any other.
        self.assertTrue(self.read_dividends(fixture("statement.xml")), self.out.getvalue())
        costs = self.dir / flex.COSTS_NAME
        kept = (costs.read_bytes(), self.dividends_file.read_bytes())

        def statement(cost, dividend, tax):
            return self.with_dividends(("900000103", "Dividends", "20270113", "12.34", "SPY"),
                                       ("900000320", "Other Fees", "20270113", cost, ""),
                                       ("900000321", "Dividends", "20270113", dividend, "SPY"),
                                       ("900000322", "Withholding Tax", "20270113", tax, "SPY"))

        zero = statement("0", "0", "0").replace(b'toDate="20270115"', b'toDate="20270116"')
        self.assertTrue(self.read_dividends(zero, now=datetime(2027, 1, 17, 2, 30, tzinfo=timezone.utc)),
                        self.out.getvalue())
        self.assertEqual((costs.read_bytes(), self.dividends_file.read_bytes()), kept, "nothing is written")
        for ledger in (costs, self.dividends_file):
            self.assertEqual(self.coverage(ledger)["covered_to"], "20270115", "and coverage advances")
        after_zero = {p.name: p.read_bytes() for p in self.dir.iterdir()}
        valid = ["-2", "5.00", "-0.75"]
        # Each formerly-zero row stated inexactly on its own, the others valid, so no other row's refusal masks it.
        for i, (ident, ledger, status_of) in enumerate((
                ("900000320", costs, lambda: self.costs_status_at(costs)),
                ("900000321", self.dividends_file, self.dividends_status),
                ("900000322", self.dividends_file, self.dividends_status))):
            with self.subTest(ident):
                for p in self.dir.iterdir():
                    if p.name not in after_zero:
                        p.unlink()
                for name, data in after_zero.items():
                    (self.dir / name).write_bytes(data)
                amounts = list(valid)
                amounts[i] = "1e-400"
                held = ledger.read_bytes()
                self.assertFalse(self.read_dividends(statement(*amounts)))
                status = status_of()
                self.assertEqual(status["state"], "set-aside")
                self.assertIn(ident, status["reason"])
                self.assertEqual(ledger.read_bytes(), held, "nothing is written to the refusing ledger")
                self.assertEqual(self.coverage(ledger)["covered_to"], "20270112", "held before the row's day")
        for name, data in after_zero.items():
            (self.dir / name).write_bytes(data)
        self.assertEqual((costs.read_bytes(), self.dividends_file.read_bytes()), kept)
        self.assertTrue(self.read_dividends(statement(*valid)), self.out.getvalue())
        ids = [json.loads(x)["id"] for x in costs.read_text().splitlines()]
        ids += [r["id"] for r in self.dividends()]
        for ident in ("900000320", "900000321", "900000322"):
            self.assertIn("ibkr-flex:" + ident, ids, "written as the first record, with no revision suffix")
        self.assertFalse(any(":restated:" in i for i in ids))

    @staticmethod
    def costs_status_at(costs):
        return json.loads(Path(str(costs) + flex.STATUS_SUFFIX).read_text())

    # A dividend always names its security, so a new one with no symbol is refused whatever its amount, checked
    # before the zero and pre-approval skips (ADR 0019, note of 2027-01-01; docs/manual/reconciliation.md).
    def test_a_new_dividend_with_no_symbol_is_refused_whatever_its_amount(self):
        kept_files = {p.name for p in self.dir.iterdir()}
        recorded = ("900000301", "Dividends", "20270113", "100.00", "SPY")
        cases = (
            ("zero dividend", [("900000309", "Dividends", "20270114", "0", "")], "20270113", "20270115"),
            ("zero payment in lieu", [("900000309", "Payment In Lieu Of Dividends", "20270114", "0", "")],
             "20270113", "20270115"),
            ("zero dividend beside an exact withholding with no symbol",
             [("900000309", "Dividends", "20270114", "0", ""),
              ("900000305", "Withholding Tax", "20270114", "-0.40", "")], "20270113", "20270115"),
            ("pre-approval dividend beside an exact withholding with no symbol",
             [("900000306", "Dividends", "20270111", "5.00", ""),
              ("900000305", "Withholding Tax", "20270113", "-0.40", "")], "20270110", "20270112"),
        )
        for name, rows, covered_to, gap_from in cases:
            with self.subTest(name):
                for p in self.dir.iterdir():
                    if p.name not in kept_files:
                        p.unlink()
                self.seed_dividends()
                self.out.seek(0)
                self.out.truncate(0)
                self.assert_dividends_alone_set_aside(self.with_dividends(recorded, *rows), rows[0][0],
                                                      "names no symbol")
                # The refused reading itself, before any following reading rewrites the status.
                self.assertNotIn("unattributed", self.dividends_status())
                self.assertNotIn("withholding 900000305 names no symbol", self.out.getvalue(),
                                 "the withholding is not reported unattributed: the dividends batch is refused")
                self.assertEqual(self.coverage(self.dividends_file)["covered_to"], covered_to)
                self.assertFalse(self.read_dividends(self.empty_statement(gap_from, "20270116")))
                self.assertEqual(self.dividends_status()["state"], "coverage-gap")

    def test_the_cli_switch_is_off_unless_asked_for(self):
        from cli import _parser as parser
        args = parser().parse_args(["flex", "--ledger", "x"])
        self.assertFalse(args.dividends)
        self.assertTrue(parser().parse_args(["flex", "--ledger", "x", "--dividends"]).dividends)

    def test_the_servers_unit_keeps_the_switch_off_until_an_engine_reads_the_file(self):
        unit = (repo / "deploy" / "systemd" / "ti-flex@.service").read_text()
        self.assertIn(" flex ", unit)
        self.assertNotIn("--dividends", unit, "ADR 0019, amended 2026-12-12: off until the engine reads the file")


if __name__ == "__main__":
    unittest.main()
