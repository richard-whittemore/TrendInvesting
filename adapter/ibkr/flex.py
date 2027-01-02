"""The Flex reader reads IBKR's Cash Transactions each weekday morning.
Transfers go into the instance's cash ledger and commissions, fees and
broker interest into its costs ledger.

`python3 -m adapter.ibkr flex ...` (cli.py) runs before the data job.
ti-flex@<instance>.timer fires three times from 05:30 New York, an IRA's
later by its stagger.conf drop-in (deploy/systemd/ti-flex@.timer;
docs/manual/reconciliation.md, "Deposits and withdrawals, read from
IBKR"). One reading:

1. asks IBKR's Flex Web Service for the owner's saved Flex query
   (SendRequest, then GetStatement, version 3), the token and query ID read
   from the instance's secrets and sent to an interactivebrokers.com address
   only, never written to a log, an error or a file;
2. reads the statement's Cash Transactions section into typed postings
   (parse_statement): deposits and withdrawals, dividends, broker interest
   paid and received, commission adjustments, other fees, each with IBKR's
   transaction ID, date, amount, currency and type. A statement whose
   account is not the instance's, that has no Cash Transactions section, or
   that is not as IBKR writes one is refused whole;
3. writes one account.cash-movement, version 2 (internal/event
   CashMovementTransferVersion; ADR 0007, ADR 0015), per deposit or
   withdrawal not yet in the instance's ledger, with the equity before it
   (equity_before), found back through the chain of runs (relay.run_chain).
   The amount and the computed equity must both fit the ledger exactly
   (_exactly_written, ADR 0019), or the cash reading is set aside.
   The first book is the starting book the owner states at the first run's
   approval (ADR 0027, starting-book amendment), so the approval's
   approved_at is the cutoff: a transfer dated before it is in that book and
   is not written (counted as in_first_book); one at or after it is always
   written, or the reading is set aside. A transfer IBKR dates by day alone
   on the approval's own New York day is taken as after it (counted as
   date_only_on_approval_day) when the approval came before that session's
   official close: the owner read the book before the day's business, so the
   book cannot hold it. After the close (an evening approval, or a day with
   no session) the day's business may be in the book or not: the reading is
   set aside as an ambiguous transfer (state "ambiguous-transfer", the
   transaction and its amount named) until the owner records which side it
   is on (record_resolutions, `flex --resolve ID=in-first-book` or
   `=after-approval`; the RESOLUTIONS_SUFFIX file beside the ledger), which
   every later reading honours (counted as resolved);
4. writes one account.cost, version 1 (internal/event CostSchemaVersion), per
   commission, fee and broker interest posting not yet in the instance's
   costs ledger (COSTS_NAME, in the cash ledger's folder; new_costs): kind
   commission, fee, interest-paid or interest-received, the amount as IBKR
   states it (negative is money out of the account), currency, as-of and
   IBKR's transaction ID. A cost dated before the New York day of the first
   run's approval is not written: it belongs to the account before the book
   was stated. Every commission posting is written, whether or not the
   journal also holds it as the commission of a fill: the reader cannot see
   the journal, so the reporter takes a commission whose transaction ID is a
   journalled fill's execution ID out of the total (internal/report,
   Costs), and the engine's reconciliation and the adapter's cash check
   leave it out of the cash (internal/reconcile; loop._transfers). Cash
   Transactions is expected to hold only "Commission
   Adjustments" under IBKR's numeric transaction IDs, the per-trade
   commissions being on the fills (dotted execution IDs); that the two never
   meet otherwise is an assumption until the first live statement is checked
   against the owner's activity statement (docs/manual/reconciliation.md). A
   cost of nothing is not written. Dividends and withholding tax are parsed
   and kept on the Statement, and written only with the dividends switch on
   (step 4a); a type KINDS does not know is counted in the status file
   (unknown_types) and said.

   The costs are read in their own step, after the cash ledger and its
   period are written and before the cash status is (_read_costs_once): the
   engine reads the status before both ledgers and delivers the costs to a
   target-weight run, where they explain the cash they moved as a transfer
   does (ADR 0019, amended 2026-12-04), so a status saying "read" is never
   delivered with a day's costs missing. A cost IBKR restates, a
   costs line not as written or a costs status that cannot be written sets
   aside the costs alone and never stops a transfer being recorded: a pending
   cash read becomes Degraded (ADR 0019, amended 2026-10-21) while
   trading-side cash waits on it. A cost IBKR restates is recorded again as
   its restatement (RESTATED), never changed, written with the reading's other
   costs and said once; the latest value counts. A restatement to nothing is a
   reversal, written as a restatement of amount 0 (only a restatement may
   be 0). A new or restated cost whose amount its JSON number cannot hold
   exactly (underflowing to 0, too large for a float, or more places than a
   float carries; _exactly_written) sets the costs aside, no cost written. Restatements
   are found by comparing amounts exactly, never as floats. The costs
   keep their own status file
   ("running" when their step starts, as the cash status) and their own
   period (COVERAGE_SUFFIX beside the costs ledger), checked as the cash
   ledger's is, so a first costs reading reaches back to the first run's
   approval day even where the cash ledger was read before.
4a. with the dividends switch on only (`flex --dividends`; ADR 0019, amended
   2026-12-12), writes one DIVIDEND_RECORD, the reader's own record (an
   engine upgrade maps it to ADR 0024's dividend), per dividend or
   withholding-tax row not yet in the dividends file (DIVIDENDS_NAME,
   beside the costs ledger; new_dividends):
   one record per IBKR row, each with its symbol, the amount as IBKR states
   it, and which row it is (posting), so a dividend and its withholding
   together are the net cash they moved. Restatements are numbered as costs'
   are, and an amount is held and compared exactly as costs' are. Its own
   step, after the costs and before the cash status, with its own status
   file and its own period (COVERAGE_SUFFIX beside it), checked
   as the costs ledger's is. A refusal sets aside the dividends alone.
   A new dividend with no symbol is always refused. From the approval day
   on, a reserved ID also refuses a new dividend or withholding even at
   zero. An exact new withholding with no symbol and an ordinary ID is
   then listed in the status (unattributed) even at zero, and the reading
   goes on without writing it (ADR 0019, 2027-01-01). The installed engine
   never reads the file, so the switch stays off until an engine that does
   is installed. With it off, nothing of the file is read or written.
5. writes the executions proof (EXECUTIONS_NAME, in the cash ledger's
   folder; ADR 0019, amended 2026-10-27, "Flex"): every execution the
   account's Trade Confirmation statement lists, by its execution ID (or
   trade ID) and time, the statement's period, the account it was checked
   against, when it was asked for, and covered_until, the moment up to which
   it lists every execution. The adapter's morning reading of the session
   before stands for that session's close only with this proof
   (loop.AdapterLoop._morning_proof). Only a Trade Confirmation statement
   is a proof: the query the secrets name as TI_IBKR_FLEX_TRADES_QUERY_ID,
   asked for in the same reading after the cash query, for the TRADES_DAYS
   New York calendar days before the reader's own day through that day
   (SendRequest's fd and td: the portal fixes the query's own period at
   Today); a statement that does not cover that period means IBKR ignored
   the dates, and the proof is set aside (_check_requested_period). The
   cash query keeps its saved period. An Activity statement
   is refreshed once a day and its securities day ends at IBKR's 8:20 p.m.
   cutoff, so its Trades section never proves an evening; with no trades
   query named the proof is "none". covered_until is the start of the
   statement's last day (toDate; IBKR's overnight session gives an
   execution late in an evening the next day's trade date) and no later
   than EXECUTION_LAG before it was asked for (IBKR: a new execution is
   typically in a newly generated Trade Confirmation report within 5 to 10
   minutes). The statement is read strictly: its TradeConfirms section must
   hold only TradeConfirm rows, each at an execution or order level, with no
   element inside it, dated with its time, of this account; a summary row
   (which totals executions it does not list), any other element, or a
   missing section sets the proof aside. Invariant: no reading leaves an
   earlier proof standing for itself. Once a reading holds the lock it
   writes the proof set aside ("not finished") before it asks IBKR for
   anything, then, when it ends, "read", "none" or "set-aside" with why,
   each whole and atomically; a reading stopped part way leaves the
   set-aside one. Only a reading that cannot open its lock leaves the
   earlier proof in place, and the adapter checks every proof's period,
   fetch time, account and coverage before it trusts it
   (read_executions). A trades query set aside fails the reading, as a
   costs refusal does, and never stops a transfer being recorded.
6. after the required writes, observes Account Capabilities from an accepted
   cash statement in <ledger>.account-capabilities.json (ACCOUNT_CAPABILITIES_SUFFIX)
   under the ledger lock, without affecting the reading (docs/manual/reconciliation.md,
   "Account Capabilities").

Each reading's period is kept beside the ledger (COVERAGE_SUFFIX): its
fromDate and covered_to, the day before its toDate. The last day of a
statement is not complete when it is read (IBKR may post a day's transfer
after its own end-of-day processing, after a reading), so it is
covered only once a later statement reads it again; the ledger's IDs keep a
transfer read twice from being written twice. A statement that starts later
than the day after covered_to leaves days in neither, and a transfer on them
would be lost when it drops out of the query's window: the reading is
refused as a coverage gap (state "coverage-gap", both days named), nothing
is written, and the kept period is not moved on. With no period kept (the
first reading, or the coverage file lost), the statement must start on or
before the New York day of the first run's approval, since every transfer
from that day on is to be written; otherwise it is a coverage gap naming
both days, read again by a statement whose period reaches back to it.
For costs and dividends, any refusal that discards the batch holds
coverage back before the earliest discarded posting's New York day,
including a valid earlier change in that batch (ADR 0019, 2027-01-01).

The equity before a transfer (equity_before) is, in order:

- the net liquidation of the last close snapshot before it, plus the
  transfers between that snapshot and it (a close snapshot is read after
  the close and holds that day's later transfers; ADR 0019, "the reading
  after the close counts as the close");
- for a transfer timed after the close, that day's close snapshot less the
  transfers of that evening from it on, itself included (that snapshot,
  read later, already holds it): equity_before_basis
  "same-day-snapshot-less-amount";
- for a transfer in the first run's window, before any snapshot, the first
  snapshot after it less the transfers up to that snapshot, itself
  included: equity_before_basis "next-snapshot-less-amount". The market's
  move between the transfer and that snapshot is in the figure; a transfer
  is never left unwritten for it (the shadow account that reads the ledger
  needs its amount and date). With no snapshot yet, the reading is set
  aside until the first close snapshot is committed.

Both approximations assume the close snapshot was read after the transfer,
as the post-close reading is (the next morning, when the data job's file
arrives, or that evening); a transfer IBKR times later that evening is taken
as held by it. A close snapshot is one
stamped as of its session's official close (snapshot.py: 4 p.m., 1 p.m. on
an early close), found by the data job's NYSE calendar, the one the adapter
stamps by (adapter/marketdata/nyse_calendar.py).

A record once written is never changed. A transfer IBKR adds a reading late
can fall in the window an already-written figure counts (a later transfer's
figure adds those since its snapshot; an earlier one's takes those from it
on, up to its snapshot's reading, off that snapshot, whatever the basis of
each): it is written,
and its record says so (note, LATER_WRITTEN_FIRST or
EARLIER_WRITTEN_FIRST; counted as out_of_order), the earlier-written
record's equity_before not revised.

The ledger is the instance's own file of cash movements, one JSON record a
line, beside its status file (STATUS_SUFFIX). The costs ledger follows the
same conventions (one JSON record a line, a record's ID ID_PREFIX and the
transaction ID, a restated posting recorded as its restatement, a torn or
foreign line refusing it before anything is appended, the cash ledger's lock,
and its own status and period files beside it saying how far it covers). The
engine reads it too and journals each cost as an input (ADR 0019, amended
2026-12-04), and nothing it holds can place an order. The cash ledger is the
seen-IDs state: a record's ID is ID_PREFIX and IBKR's transaction ID, so a transfer already
in it is never written again, however often its statement is read, and a
transfer IBKR restates with another amount, date or currency refuses the
reading rather than being written twice or silently changed (a cost IBKR
restates is the opposite: a valid restatement is appended to the costs
ledger as its own record, and only an invalid one or an unreadable ledger
sets the costs aside). It is not the engine's
durable log: the engine writes that alone (ADR 0027). The engine reads the
ledger and this status file (its -cash-ledger) and journals each record and
status as an input, so a journalled transfer explains the cash it moved in a
reconciliation, and a cash difference on a day the status does not cover is
pending rather than Degraded (ADR 0019, amended 2026-10-21); a record cannot
place an order. The adapter's cash-drift check subtracts the journalled
transfers before its bound (loop.AdapterLoop._transfers) and stays the
cross-check: a transfer the reader missed still shows as drift.

Fail closed (AGENTS.md): any refusal, a token IBKR rejects or a service
error sets the reader aside for this reading. Nothing is written to the
ledger, the status file records "set-aside" with why (and IBKR's error
code), and read_once returns False, which the command turns into exit
status 1, a failed unit. A costs refusal alone sets aside the costs alone
(their status file says why) and also returns False. The next firing reads again; a good reading
clears it. Trading does not depend on it: while it is set aside, a cash
difference waits at most two sessions for it before the account is Degraded
on cash. Standard library only, and the adapter's own reader of the engine's
durable log (relay.py).
"""
import fcntl
import json
import math
import os
import re
import time
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ElementTree
from collections import deque, namedtuple
from contextlib import contextmanager
from datetime import date, datetime, time as clock, timedelta, timezone
from decimal import MAX_PREC, Decimal, Inexact, InvalidOperation, Overflow, localcontext
from zoneinfo import ZoneInfo

from json_names import stated_once
from masking import mask_account_numbers
from relay import LOG_INPUT, RUN_APPROVED, ResolveRefused, run_chain
from wire import kinds, marketdata_module

nyse_calendar = marketdata_module("nyse_calendar")

CASH_MOVEMENT = kinds.CASH_MOVEMENT_TRANSFER
COST = kinds.COST
# A dividend or its withholding tax in the dividends file: the reader's own record, never ADR 0024's journalled
# market.corporate-action, which an engine upgrade maps it to (ADR 0019, amended 2026-12-12).
DIVIDEND_RECORD = ("ibkr-flex.dividend", 1)
ACCOUNT_SNAPSHOT = kinds.ACCOUNT_SNAPSHOT
# The account snapshots whose net liquidation the reader takes the equity before a transfer from: Boost's version 3
# and an IRA's version 4 (AccountSnapshotCashVersion), version 3's fields with the cash beside them (ADR 0026 point 2).
# Any other version is refused, never read as if absent (ADR 0015).
# D7-F changes position units; version 7 omits settled cash. Neither changes
# the equity or currency this reader uses (ADR 0015; ADR 0026).
ACCOUNT_SNAPSHOT_VERSIONS = (
    kinds.ACCOUNT_SNAPSHOT[1], kinds.ACCOUNT_SNAPSHOT_CASH[1], kinds.ACCOUNT_SNAPSHOT_FRACTIONAL_CASH[1],
    kinds.ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH[1])
# The operator.run.approved versions that state the starting book.
FIRST_RUN_APPROVAL_VERSIONS = tuple(v for v in kinds.RUN_APPROVED_VERSIONS if v >= kinds.RUN_APPROVED_BOOK_FROM)
# internal/event EquityBeforeNextSnapshotLessAmount and EquityBeforeSameDaySnapshotLessAmount.
NEXT_SNAPSHOT_LESS_AMOUNT = "next-snapshot-less-amount"
SAME_DAY_SNAPSHOT_LESS_AMOUNT = "same-day-snapshot-less-amount"
BASES = (NEXT_SNAPSHOT_LESS_AMOUNT, SAME_DAY_SNAPSHOT_LESS_AMOUNT)
SOURCE = "ibkr-flex"
ID_PREFIX = "ibkr-flex:"
STATUS_SUFFIX = ".status.json"
COVERAGE_SUFFIX = ".coverage.json"
ACCOUNT_CAPABILITIES_SUFFIX = ".account-capabilities.json"
COSTS_NAME = "costs.jsonl"
# The dividends file, beside the costs ledger, written only with the dividends switch on (ADR 0019, amended
# 2026-12-12: the installed engine never reads it, so nothing it reads changes).
DIVIDENDS_NAME = "dividends.jsonl"
COVERAGE_FIELDS = ("from_date", "covered_to")
# The executions proof, in the cash ledger's folder (step 5 of the module).
EXECUTIONS_NAME = "executions.json"
# How long before the moment it was asked for a statement is taken to list every execution. Rule: IBKR's Flex Web
# Service documentation: "Typically a new execution will be available for inclusion in a newly generated Flex Query
# report within 5 to 10 minutes"; six times that is the margin (ADR 0019, amended 2026-10-27).
EXECUTION_LAG = timedelta(minutes=60)
# The New York calendar days before the reader's own day the trades query asks for, through that day: the portal
# fixes a Trade Confirmation query's period at Today, so the reader asks for the dates itself (SendRequest fd and
# td); seven days reach back past any long weekend to the session the morning reading proves (step 5 of the module).
TRADES_DAYS = 7
# The one section an execution is read from: a Trade Confirmation statement's (step 5 of the module).
TRADE_CONFIRMS = ("TradeConfirms", "TradeConfirm")
# The levels of detail a TradeConfirm row may have: each is one execution, or one order's executions together,
# dated by its own time. Every other level (a summary) totals executions it does not list, and is refused.
EXECUTION_LEVELS = frozenset(("EXECUTION", "ORDER"))
PROOF_READ, PROOF_NONE, PROOF_SET_ASIDE = "read", "none", "set-aside"
PROOF_FIELDS = {PROOF_READ: ("account_id", "checked_at", "covered_until", "executions", "fetched_at", "from_date",
                             "query", "section", "state", "to_date"),
                PROOF_NONE: ("account_id", "checked_at", "reason", "state"),
                PROOF_SET_ASIDE: ("account_id", "checked_at", "code", "reason", "state")}
# The owner's decisions on transfers dated by day alone on an evening approval's day: {transaction ID: decision}.
RESOLUTIONS_SUFFIX = ".resolutions.json"
IN_FIRST_BOOK = "in-first-book"
AFTER_APPROVAL = "after-approval"
DECISIONS = (IN_FIRST_BOOK, AFTER_APPROVAL)
LOCK_SUFFIX = ".lock"

# IBKR's Flex Web Service, version 3. GetStatement's address comes from
# SendRequest's answer; the token is sent only to an https address on
# IBKR_HOST, and a redirect is never followed (_NoRedirect): the token rides
# in the query string, which a redirect would re-send to its Location.
SEND_REQUEST_URL = "https://ndcdyn.interactivebrokers.com/AccountManagement/FlexWebService/SendRequest"
FLEX_VERSION = "3"
IBKR_HOST = re.compile(r"(?:[a-z0-9-]+\.)*interactivebrokers\.com")
USER_AGENT = "TrendInvesting-flex-reader/1"
REQUEST_TIMEOUT = 60
# A statement IBKR is still generating (code 1019) is asked for again every
# GENERATION_WAIT seconds, GENERATION_ATTEMPTS times in all. With each
# request taking up to REQUEST_TIMEOUT, a reading's worst case is SendRequest
# and every attempt to their timeout plus the waits, and up to three 1018
# answers asked again after RATE_BACKOFF (about 41 minutes), for each query
# a reading asks for (two with a trades query); ti-flex@.service's
# TimeoutStartSec is above it, and a reading stopped
# anyway leaves its status file saying "running" (read_once).
GENERATION_WAIT = 10
GENERATION_ATTEMPTS = 30
GENERATING = "1019"
# IBKR's Flex Web Service limits each token to 1 request a second and 10 a minute (SendRequest's reference), and
# answers 1018 ("Too many requests have been made from this token") beyond them. Every request, SendRequest and each
# GetStatement poll, waits for its turn (_Pacer); a 1018 is asked again after each of RATE_BACKOFF's waits, at most
# that many times a query, before the reading is set aside. The trades query starts QUERY_GAP after the cash query.
TOO_MANY_REQUESTS = "1018"
MIN_REQUEST_GAP = 1.0
REQUESTS_PER_MINUTE = 10
RATE_BACKOFF = (10, 30, 60)
QUERY_GAP = 5
# One reading runs at a time on the server, whichever account's token it uses (an account with its own IBKR login
# has its own token; docs/manual/reconciliation.md, "What you set up once"): an exclusive flock on the Flex
# state root (the folder holding each account's ledger folder; token_root), taken after the account's own lock and
# held for the whole reading. Its holder waits TOKEN_COOLDOWN on the steady clock before its first request, so its
# requests never share a minute with the holder's before it, even one killed straight after a request. A reading
# waits for it at most TOKEN_LOCK_WAIT, asking every TOKEN_LOCK_POLL, then sets itself aside, asking IBKR nothing.
TOKEN_LOCK_WAIT = 240
TOKEN_LOCK_POLL = 5
# A second past the minute the rate is measured over, so no request of the next holder's is inside it.
TOKEN_COOLDOWN = 61
# IBKR's error codes that say the token, its account or the query is not
# accepted: the owner's setup must change, so the reading is set aside as
# rejected. Every other code is the service's own (busy, not ready, a
# statement that could not be generated): set aside as unavailable.
REJECTED_CODES = frozenset(("1010", "1011", "1012", "1013", "1014", "1015", "1016", "1020"))
TOKEN_EXPIRED = "token expired: generate a new one with that account's paper login"

# A posting is dated by its dateTime alone, the only date field read (a
# report date or settle date is not when the cash moved). IBKR's
# documentation gives yyyyMMdd, or yyyyMMdd;HHmmss with a time, as the Flex
# query's default formats, which the owner keeps. That it is New York time
# is an assumption until the first live statement is checked against the
# owner's activity statement (docs/manual/reconciliation.md). A date alone
# is taken as the start of that New York day, and the posting is marked as
# dated by day alone (Posting.dated_only).
NEW_YORK = ZoneInfo("America/New_York")
FLEX_DATE = re.compile(r"([0-9]{4})([0-9]{2})([0-9]{2})(?:;([0-9]{2})([0-9]{2})([0-9]{2}))?")
FLEX_DAY = re.compile(r"[0-9]{8}")
# An amount is ASCII digits with an optional sign, decimal point and exponent; Decimal alone accepts spaces,
# underscores and non-ASCII digits, even in a reversal (docs/manual/reconciliation.md, "Amounts are kept exact";
# ADR 0019, 2027-01-01).
FLEX_AMOUNT = re.compile(r"[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[Ee][+-]?[0-9]+)?")

# The kinds of posting, from IBKR's Cash Transactions type. TRANSFER goes to the cash ledger, COST_KINDS to the
# costs ledger and DIVIDEND_POSTINGS, with the dividends switch on, to the dividends file; the others are kept on
# the Statement and not written.
TRANSFER = "transfer"
DIVIDEND = "dividend"
WITHHOLDING_TAX = "withholding-tax"
INTEREST_PAID = "interest-paid"
INTEREST_RECEIVED = "interest-received"
COMMISSION = "commission"
FEE = "fee"
OTHER = "other"
KINDS = {
    "Deposits/Withdrawals": TRANSFER,
    "Deposits & Withdrawals": TRANSFER,
    "Dividends": DIVIDEND,
    "Payment In Lieu Of Dividends": DIVIDEND,
    "Withholding Tax": WITHHOLDING_TAX,
    "Broker Interest Paid": INTEREST_PAID,
    "Broker Interest Received": INTEREST_RECEIVED,
    "Commission Adjustments": COMMISSION,
    "Other Fees": FEE,
    "Advisor Fees": FEE,
}

COST_KINDS = ("commission", "fee", "interest-paid", "interest-received")  # internal/event CostKinds
# The postings the dividends file records, one record per IBKR row (ADR 0019, amended 2026-12-12).
DIVIDEND_POSTINGS = (DIVIDEND, WITHHOLDING_TAX)

Posting = namedtuple("Posting", "transaction_id kind ibkr_type as_of amount currency dated_only symbol",
                     defaults=("",))
"""One Cash Transactions row: IBKR's transaction ID, the kind (KINDS, else OTHER), IBKR's own type, when (UTC,
a whole second), the amount (a Decimal, signed as IBKR states it), its currency, whether IBKR dated it by day
alone (as_of then the start of that New York day), and the symbol IBKR names ("" when the row names none)."""

Statement = namedtuple("Statement", "account_id from_date to_date postings")
"""The instance's Flex statement: its account, the period IBKR states (yyyyMMdd, from_date not after to_date), and
every detail posting in order."""

RECORD_FIELDS = ("id", "type", "schema_version", "event_time", "source", "payload")
OPTIONAL_RECORD_FIELDS = ("note",)
MAX_JSON_DECIMAL_LENGTH = 64  # internal/event maxJSONDecimalLength
MAX_JSON_DECIMAL_EXPONENT = 400  # internal/event maxJSONDecimalExponent
# A record's note, beside the engine's payload (internal/event CashMovementPayload, which has no field for it):
# the transfer was added a reading late, after a record from the same snapshot whose figure it belongs in.
LATER_WRITTEN_FIRST = ("a later transfer in the same interval was written first; its equity_before omits this one "
                       "and is not revised")
EARLIER_WRITTEN_FIRST = ("an earlier transfer in the same interval was written first; its equity_before omits this "
                         "one and is not revised")
NOTES = (LATER_WRITTEN_FIRST, EARLIER_WRITTEN_FIRST)
PAYLOAD_FIELDS = ("as_of", "amount", "equity_before", "currency", "transaction_id")
COST_PAYLOAD_FIELDS = ("kind", "amount", "currency", "as_of", "transaction_id")
# A row's symbol, amount, currency and date as IBKR states them, with its transaction ID and which row it is: the
# reader's own fields, never ADR 0024's payload (ADR 0019, amended 2026-12-12).
DIVIDEND_PAYLOAD_FIELDS = ("kind", "posting", "symbol", "effective_at", "cash_amount", "currency",
                           "transaction_id")
# A cost IBKR restates is recorded again, never changed: a costs record whose ID is the cost's with RESTATED and the
# restatement's number (1, 2, ...) appended, holding the value IBKR now states and a note naming both; the latest
# counts (internal/report, ParseCostLedger).
RESTATED = ":restated:"
# No new cost record may hold this anywhere in its transaction ID: the engine splits a cost record's ID at the
# first RESTATED after ID_PREFIX (internal/event FlexCostID), so an ID such as "restated:7", or a correction of
# "restated" or "T:restated", is one it refuses. Wider than that split on purpose, so no cost record the reader
# writes can be refused (ADR 0019, note of 2027-01-01). Recorded lines are still read by _own_transaction_id.
COST_ID_REFUSED = "restated"
RESTATED_NOTE = "restated: was "
OPTIONAL_PAYLOAD_FIELDS = ("equity_before_basis",)


class StatementRefused(ValueError):
    """The statement, or the ledger beside it, cannot be read as written; nothing of it is taken."""


class CoverageGap(StatementRefused):
    """The statement leaves days uncovered, or ends too early to be current (_check_coverage)."""


class _LateStart(CoverageGap):
    """Keep the actual start so a refusal that reduces coverage can name the new required start (ADR 0019)."""

    def __init__(self, from_date, covered_to, reread):
        self.from_date = from_date
        super().__init__("the Flex statement starts on {}, but the last reading covered up to {}. "
                         "Nothing is written. Widen the Flex query's period in Client Portal to reach back to {} "
                         "and start this reader again (docs/manual/reconciliation.md)".format(
                             from_date, covered_to, _day_text(reread)))


class AmountRefused(StatementRefused):
    """A cost or dividend amount the reader cannot write exactly (ADR 0019, 2027-01-01)."""


class AmbiguousTransfer(StatementRefused):
    """A transfer dated by day alone on the day of a first-run approval given after that session's close, with no
    decision recorded by the owner: whether the starting book holds it is not known."""

    def __init__(self, message, ids=()):
        super().__init__(message)
        self.ids = tuple(ids)


class FlexRejected(Exception):
    """IBKR rejected the token, its account or the query: code and IBKR's message, never the token."""

    def __init__(self, code, message):
        # docs/manual/reconciliation.md, "What you set up once", steps 2–3,
        # and docs/runbooks/lightsail-deployment.md, "The Flex reader".
        if code == "1012":
            message = TOKEN_EXPIRED + ". " + message
        super().__init__("IBKR's Flex Web Service rejected the token or the query (error {}: {})".format(
            code, message))
        self.code = code


class FlexUnavailable(Exception):
    """IBKR's Flex Web Service did not give the statement: code (None for a network failure) and why."""

    def __init__(self, code, why):
        super().__init__("IBKR's Flex Web Service gave no statement ({}{})".format(
            "error {}: ".format(code) if code else "", why))
        self.code = code


def mask(text, *secrets):
    """text with each secret, and anything shaped like an IBKR account number (masking), replaced: errors are
    pasted."""
    for secret in secrets:
        if secret:
            text = text.replace(secret, "<secret>")
    return mask_account_numbers(text)


def _flex_time(text, where):
    match = FLEX_DATE.fullmatch(text or "")
    if not match:
        raise StatementRefused("{} has the date {!r}, not yyyyMMdd or yyyyMMdd;HHmmss (keep the Flex query's "
                               "default date and time formats)".format(where, text))
    parts = [int(p) for p in match.groups() if p is not None]
    try:
        local = datetime(*parts, tzinfo=NEW_YORK)
        return local.astimezone(timezone.utc), len(parts) == 3
    except (ValueError, OverflowError):
        raise StatementRefused("{} has the date {!r}, which is not a date".format(where, text)) from None


def _flex_day(text):
    """The date of a yyyyMMdd text, or None."""
    if not FLEX_DAY.fullmatch(text or ""):
        return None
    try:
        return datetime.strptime(text, "%Y%m%d").date()
    except ValueError:
        return None


def _account_statement(data, account_id):
    """The FlexStatement element for account_id in the Flex query response data (bytes); StatementRefused otherwise."""
    try:
        root = ElementTree.fromstring(data)
    except ElementTree.ParseError:
        raise StatementRefused("the Flex statement is not XML as IBKR writes it") from None
    if root.tag != "FlexQueryResponse":
        raise StatementRefused("the Flex answer is a {}, not a statement (FlexQueryResponse)".format(root.tag))
    statements = root.findall("./FlexStatements/FlexStatement")
    if not statements:
        raise StatementRefused("the Flex statement holds no FlexStatement")
    mine = [s for s in statements if s.get("accountId") == account_id]
    if not mine:
        raise StatementRefused("the Flex statement is for {} account(s), not this instance's account; the query "
                               "must cover this instance's account".format(len(statements)))
    if len(mine) > 1:
        raise StatementRefused("the Flex statement holds this instance's account {} times".format(len(mine)))
    return mine[0]


def parse_statement(data, account_id):
    """The Statement for account_id in the Flex query response data (bytes); StatementRefused otherwise."""
    activity = _account_statement(data, account_id)
    return _cash_statement(activity, account_id, _cash_rows(activity, account_id))


def _cash_rows(statement, account_id):
    """Collect postings and parse failures. Continue after a failure so each ledger can find its earliest
    discarded posting (ADR 0019, 2027-01-01). Only _cash_statement accepts a statement for recording."""
    section = statement.find("CashTransactions")
    if section is None:
        raise StatementRefused("the Flex statement has no Cash Transactions section; add it to the Flex query in "
                               "Client Portal (docs/manual/reconciliation.md)")
    postings, failures, seen = [], [], set()

    def posting(row, where):
        if row.get("accountId", account_id) != account_id:
            raise StatementRefused("{} is for another account".format(where))
        transaction_id = row.get("transactionID") or ""
        if not transaction_id.strip() or transaction_id != transaction_id.strip():
            raise StatementRefused("{} has no transaction ID".format(where))
        if transaction_id in seen:
            raise StatementRefused("the Flex statement states transaction {} twice".format(transaction_id))
        seen.add(transaction_id)
        ibkr_type = row.get("type") or ""
        if not ibkr_type:
            raise StatementRefused("{} (transaction {}) has no type".format(where, transaction_id))
        currency = row.get("currency") or ""
        if not re.fullmatch(r"[A-Z]{3}", currency):
            raise StatementRefused("{} (transaction {}) has no currency".format(where, transaction_id))
        text = row.get("amount") or ""
        try:
            if not FLEX_AMOUNT.fullmatch(text):
                raise InvalidOperation
            amount = Decimal(text)
        except InvalidOperation:
            raise StatementRefused("{} (transaction {}) has an amount that is not a number".format(
                where, transaction_id)) from None
        if not amount.is_finite():
            raise StatementRefused("{} (transaction {}) has an amount that is not finite".format(where, transaction_id))
        as_of, dated_only = _flex_time(row.get("dateTime"), "{} (transaction {})".format(where, transaction_id))
        return Posting(transaction_id, KINDS.get(ibkr_type, OTHER), ibkr_type, as_of, amount, currency,
                       dated_only, row.get("symbol") or "")

    for n, row in enumerate(section.findall("CashTransaction"), 1):
        where = "Cash Transactions row {}".format(n)
        if row.get("levelOfDetail", "DETAIL") not in ("DETAIL", ""):
            continue  # a SUMMARY row totals the detail rows beside it
        try:
            postings.append(posting(row, where))
        except StatementRefused as refused:
            failures.append((row, refused))
    return postings, failures


def _cash_statement(statement, account_id, rows):
    """Refuse the whole statement on any malformed row (docs/manual/reconciliation.md, "Amounts are kept exact")."""
    postings, failures = rows
    if failures:
        raise failures[0][1]
    from_date, to_date = statement.get("fromDate"), statement.get("toDate")
    first, last = _flex_day(from_date), _flex_day(to_date)
    if first is None or last is None or first > last:
        raise StatementRefused("the Flex statement does not state its period as fromDate and toDate (yyyyMMdd, the "
                               "first not after the last), so the days it covers cannot be checked")
    return Statement(account_id, from_date, to_date, postings)


def _account_capabilities(statement, account_id):
    """Read Account Information in the selected FlexStatement (docs/manual/reconciliation.md, "Account Capabilities").
    Only the three exact capabilities may leave the statement. Free text can contain account numbers (ADR 0028).
    """
    sections = list(statement.iter("AccountInformation"))
    if not sections:
        return {"state": "absent"}
    if len(sections) != 1 or len(sections[0]):
        return {"state": "repeated"}
    section = sections[0]
    if section.get("accountId", account_id) != account_id:
        return {"state": "other-account"}
    value = section.get("accountCapabilities")
    if value is None:
        return {"state": "missing"}
    if value in ("Cash", "Margin", "Portfolio Margin"):
        return {"state": "present", "capability": value}
    return {"state": "unrecognised"}


def _write_account_capabilities(path, observation):
    """Replace only the observation under the ledger lock (docs/manual/reconciliation.md, "Account Capabilities").
    Remove a stale temporary entry, then require a new file so a link cannot redirect the write.
    A directory sync failure leaves the replacement visible but durability uncertain.
    """
    def create_tmp(tmp, _flags):
        return os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o666)

    tmp = path + ".tmp"
    try:
        os.unlink(tmp)
    except FileNotFoundError:
        pass
    try:
        _write_whole(path, json.dumps(observation, sort_keys=True) + "\n", opener=create_tmp)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def _observe_account_capabilities(statement, account_id, ledger_path, checked_at, say):
    """Record IBKR's observation separately from the configured account_type (ADR 0026, amendment of 2026-12-25).
    Neither the file nor its log line may set the reading aside (docs/manual/reconciliation.md, "Account Capabilities").
    """
    try:
        observation = _account_capabilities(statement, account_id)
        observation["checked_at"] = checked_at
        _write_account_capabilities(ledger_path + ACCOUNT_CAPABILITIES_SUFFIX, observation)
        message = observation["state"]
        if "capability" in observation:
            message += " ({})".format(observation["capability"])
        say("flex: account capabilities: " + message)
    except Exception:
        try:
            say("flex: account capabilities: could not be recorded")
        except Exception:
            pass


Executions = namedtuple("Executions", "section from_date to_date rows")
"""The executions a Flex statement lists: its section's name, its period (yyyyMMdd) and each (ID, time) row."""


def parse_executions(data, account_id):
    """The Executions of account_id in data's TradeConfirms section, or None when the statement has no such section;
    StatementRefused when the statement, the section or a row is not as IBKR writes one (step 5 of the module)."""
    statement = _account_statement(data, account_id)
    section_tag, row_tag = TRADE_CONFIRMS
    section = statement.find(section_tag)
    if section is None:
        return None
    rows, seen = [], set()
    for n, row in enumerate(section, 1):
        where = "{} row {}".format(section_tag, n)
        if row.tag != row_tag:
            raise StatementRefused("{} is a {} element, not a {}: a section not as IBKR writes it proves "
                                   "nothing".format(where, row.tag, row_tag))
        level = row.get("levelOfDetail", "")
        if level not in EXECUTION_LEVELS:
            raise StatementRefused("{} is at level of detail {!r}, not an execution's or an order's: a summary "
                                   "totals executions it does not list, so the statement proves nothing; set the "
                                   "Trade Confirmation query to list executions (docs/manual/reconciliation.md)"
                                   .format(where, level))
        if row.get("accountId", account_id) != account_id:
            raise StatementRefused("{} is for another account".format(where))
        ident = row.get("execID") or row.get("ibExecID") or row.get("tradeID") or ""
        if not ident.strip() or ident != ident.strip():
            raise StatementRefused("{} has no execution or trade ID".format(where))
        if len(row):
            raise StatementRefused("{} (execution {}) holds an element inside it, which IBKR's rows do not"
                                   .format(where, ident))
        at, dated_only = _flex_time(row.get("dateTime"), "{} (execution {})".format(where, ident))
        if dated_only:
            raise StatementRefused("{} (execution {}) is dated by day alone, so whether it came after a close is not "
                                   "known; keep the Flex query's default date/time format, with the time "
                                   "(docs/manual/reconciliation.md)".format(where, ident))
        if (ident, at) not in seen:
            seen.add((ident, at))
            rows.append((ident, at))
    first, last = _flex_day(statement.get("fromDate")), _flex_day(statement.get("toDate"))
    if first is None or last is None or first > last:
        raise StatementRefused("the Flex statement does not state its period as fromDate and toDate (yyyyMMdd, the "
                               "first not after the last), so the executions it covers cannot be checked")
    return Executions(section_tag, statement.get("fromDate"), statement.get("toDate"), rows)


def covered_until(to_date, fetched_at):
    """The moment up to which a statement ending on to_date (yyyyMMdd), asked for at fetched_at, lists every
    execution: the start of its last New York day, and no later than EXECUTION_LAG before it was asked for (step 5 of
    the module)."""
    start = datetime.combine(_flex_day(to_date), clock(0), tzinfo=NEW_YORK).astimezone(timezone.utc)
    return min(start, fetched_at - EXECUTION_LAG)


def executions_path(ledger_path):
    """The executions proof's file: EXECUTIONS_NAME beside the cash ledger."""
    return os.path.join(os.path.dirname(os.path.abspath(ledger_path)), EXECUTIONS_NAME)


Proof = namedtuple("Proof", "state reason fetched_at from_day to_day covered_until executions")
"""The executions proof as read (read_executions): its state, why when it is not "read", and for one that is the
moment its statement was asked for, its first and last days (dates), covered_until and each (ID, time) execution."""


def read_executions(path, account_id):
    """The executions proof at path, for account_id, as a Proof, or None when none is written; StatementRefused when
    it is not as this reader writes it: its fields, its period, its fetch time after the reading began, the coverage
    the rule gives for that period and fetch time (covered_until), and its account (step 5 of the module)."""
    try:
        with open(path, encoding="utf-8") as f:
            text = f.read()
    except FileNotFoundError:
        return None
    except (OSError, UnicodeDecodeError) as err:
        raise StatementRefused("the executions proof {} cannot be read: {}".format(path, err)) from None
    refused = StatementRefused("the executions proof {} is not as the Flex reader writes it".format(path))
    try:
        proof = json.loads(text)
    except ValueError:
        raise refused from None
    if not isinstance(proof, dict):
        raise refused
    state = proof.get("state")
    if not isinstance(state, str) or state not in PROOF_FIELDS or tuple(sorted(proof)) != PROOF_FIELDS[state]:
        raise refused
    if not isinstance(proof["account_id"], str) or not proof["account_id"]:
        raise refused
    if proof["account_id"] != account_id:
        raise StatementRefused("the executions proof {} is for another account: a proof stands only for the account "
                               "its statement was checked against".format(path))
    try:
        checked_at = _strict_stamp(proof["checked_at"])
        if state != PROOF_READ:
            if not isinstance(proof["reason"], str):
                raise ValueError("its reason")
            return Proof(state, proof["reason"], None, None, None, None, [])
        if not isinstance(proof["executions"], list) or not all(
                isinstance(e, dict) and tuple(sorted(e)) == ("at", "id") and isinstance(e["id"], str) and e["id"]
                for e in proof["executions"]):
            raise ValueError("an execution")
        executions = [(e["id"], _strict_stamp(e["at"])) for e in proof["executions"]]
        first, last = _flex_day(proof["from_date"]), _flex_day(proof["to_date"])
        if first is None or last is None or first > last:
            raise ValueError("its period")
        fetched_at = _strict_stamp(proof["fetched_at"])
        if fetched_at < checked_at:
            raise ValueError("its fetch time")
        covered = _strict_stamp(proof["covered_until"])
        if covered != covered_until(proof["to_date"], fetched_at):
            raise ValueError("its coverage")
        if proof["query"] != "trades" or proof["section"] != TRADE_CONFIRMS[0]:
            raise ValueError("its section")
        return Proof(state, "", fetched_at, first, last, covered, executions)
    except (KeyError, TypeError, ValueError, AttributeError, OverflowError):
        raise refused from None


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Refuses every redirect: urllib then raises the 3xx as an HTTPError, an OSError, so the reading is set aside."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


_OPENER = urllib.request.build_opener(_NoRedirect)


def _get(url, params):
    """The body IBKR answers a GET of url with params, never following a redirect; OSError (urllib's) on any
    failure."""
    request = urllib.request.Request(url + "?" + urllib.parse.urlencode(params), headers={"User-Agent": USER_AGENT})
    with _OPENER.open(request, timeout=REQUEST_TIMEOUT) as response:
        return response.read()


def _answer(data, step):
    """(status, code, message, element) of a FlexStatementResponse; None when data is not one."""
    try:
        root = ElementTree.fromstring(data)
    except ElementTree.ParseError:
        raise FlexUnavailable(None, "its {} answer is not XML".format(step)) from None
    if root.tag != "FlexStatementResponse":
        return None
    return ((root.findtext("Status") or "").strip(), (root.findtext("ErrorCode") or "").strip(),
            (root.findtext("ErrorMessage") or "").strip(), root)


def _failed(code, message):
    if code in REJECTED_CODES:
        return FlexRejected(code, message)
    return FlexUnavailable(code or None, message or "no reason given")


def _ask(get, url, params, step, token):
    try:
        return get(url, params)
    except (OSError, ValueError) as err:  # urllib's URLError and HTTPError are OSErrors
        raise FlexUnavailable(None, "its {} could not be reached: {}".format(step, mask(
            getattr(err, "reason", None) and str(err.reason) or type(err).__name__, token))) from None


class _Pacer:
    """Waits before each request until it keeps IBKR's per-token rate: MIN_REQUEST_GAP after the one before, and no
    more than REQUESTS_PER_MINUTE in any 60 seconds. One pacer serves every request of a reading."""

    def __init__(self, sleep, monotonic):
        self._sleep, self._clock, self._sent = sleep, monotonic, deque()

    def wait(self):
        now = self._clock()
        while self._sent and now - self._sent[0] >= 60:
            self._sent.popleft()
        delay = 0.0
        if self._sent:
            delay = max(delay, MIN_REQUEST_GAP - (now - self._sent[-1]))
        if len(self._sent) >= REQUESTS_PER_MINUTE:
            delay = max(delay, 60 - (now - self._sent[0]))
        # Never negative, never more than the minute the rate is measured over: a clock stepping back cannot make an
        # unbounded wait.
        delay = min(max(delay, 0.0), 60.0)
        if delay > 0:
            self._sleep(delay)
            now = max(self._clock(), now + delay)
        # Taken just before the request goes, with nothing between: the time the rate is measured from.
        self._sent.append(now)
        while len(self._sent) > REQUESTS_PER_MINUTE:
            self._sent.popleft()


def token_root(ledger_path):
    """The Flex state root the token lock is held on: the folder holding each account's ledger folder."""
    return os.path.dirname(os.path.dirname(os.path.abspath(ledger_path)))


def _open_root(root):
    """The Flex state root opened for its lock (a directory opened to read: its flock needs no write)."""
    return os.open(root, os.O_RDONLY)


class _TokenLock:
    """The server's one turn at IBKR's Flex service, across every account's reader (TOKEN_LOCK_WAIT, TOKEN_COOLDOWN).

    A reader that takes the token waits TOKEN_COOLDOWN on the steady clock before its first request, whatever the
    holder before it did: one killed straight after a request leaves no cooldown of its own, and no record or wall
    clock is trusted for it."""

    def __init__(self, ledger_path, sleep, monotonic):
        self._root, self._sleep, self._clock, self._fd = token_root(ledger_path), sleep, monotonic, None

    def acquire(self):
        """(held, why): True and None once held and its minute waited out; False and why otherwise: another reader
        holding it for TOKEN_LOCK_WAIT (TOKEN_BUSY), or the root that cannot be opened or locked, at once."""
        try:
            fd = _open_root(self._root)
        except OSError as err:
            return False, "the Flex state root {} cannot be opened for the token lock ({}), so this reading asked " \
                          "IBKR nothing".format(self._root, err.strerror or err)
        deadline = self._clock() + TOKEN_LOCK_WAIT
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if self._clock() >= deadline:
                    os.close(fd)
                    return False, TOKEN_BUSY
                self._sleep(TOKEN_LOCK_POLL)
            except OSError as err:
                os.close(fd)
                return False, "the Flex state root {} cannot be locked ({}), so this reading asked IBKR " \
                              "nothing".format(self._root, err.strerror or err)
        self._fd = fd
        self._sleep(TOKEN_COOLDOWN)
        return True, None

    def release(self):
        """Let the next reader have the token; the descriptor is closed whatever happens."""
        if self._fd is None:
            return
        try:
            fcntl.flock(self._fd, fcntl.LOCK_UN)
        finally:
            os.close(self._fd)
            self._fd = None


TOKEN_BUSY = ("another Flex reader on this server held the Flex token for {} seconds (one reading runs at a "
              "time on the server, whichever account's token it uses, and IBKR limits a token to 1 request a second "
              "and 10 a minute), so this reading asked "
              "IBKR nothing; the next firing reads again (docs/manual/reconciliation.md)").format(TOKEN_LOCK_WAIT)


def fetch_statement(token, query_id, get=_get, sleep=time.sleep, period=None, monotonic=time.monotonic, pacer=None):
    """The Flex query response (bytes) for query_id; FlexRejected or FlexUnavailable otherwise, never quoting token.

    period, when given, is (fromDate, toDate) as yyyyMMdd, sent as SendRequest's fd and td, which override the
    query's saved period (IBKR's Flex Web Service v3, SendRequest: "If fd is used, the td parameter is required")."""
    pacer = pacer or _Pacer(sleep, monotonic)
    backoff = list(RATE_BACKOFF)

    def ask(url, params, step):
        """One request, in its turn; a 1018 answer asked again after the next backoff while one is left."""
        while True:
            pacer.wait()
            data = _ask(get, url, params, step, token)
            answer = _answer(data, step)
            if answer is not None and answer[1] == TOO_MANY_REQUESTS and backoff:
                sleep(backoff.pop(0))
                continue
            return data, answer

    params = {"t": token, "q": query_id, "v": FLEX_VERSION}
    if period is not None:
        params["fd"], params["td"] = period
    _, answer = ask(SEND_REQUEST_URL, params, "SendRequest")
    if answer is None:
        raise FlexUnavailable(None, "its SendRequest answer is not a FlexStatementResponse")
    status, code, message, root = answer
    if status != "Success":
        raise _failed(code, mask(message, token))
    reference = (root.findtext("ReferenceCode") or "").strip()
    url = (root.findtext("Url") or "").strip()
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme != "https" or not IBKR_HOST.fullmatch(parsed.hostname or "") or parsed.query:
        raise FlexUnavailable(None, "its SendRequest answer names a statement address that is not IBKR's, so the "
                                    "token is not sent there")
    if not reference.isdigit():
        raise FlexUnavailable(None, "its SendRequest answer has no reference code")
    for attempt in range(GENERATION_ATTEMPTS):
        data, answer = ask(url, {"t": token, "q": reference, "v": FLEX_VERSION}, "GetStatement")
        if answer is None:
            return data
        _, code, message, _ = answer
        if code != GENERATING:
            raise _failed(code, mask(message, token))
        if attempt + 1 < GENERATION_ATTEMPTS:
            sleep(GENERATION_WAIT)
    raise FlexUnavailable(GENERATING, "the statement was still being generated after {} seconds".format(
        GENERATION_WAIT * GENERATION_ATTEMPTS))


def _stamp(moment):
    utc = moment.astimezone(timezone.utc)
    # Not %Y: Linux before Python 3.13 leaves off a year's leading zeros.
    return f"{utc.year:04d}" + utc.strftime("-%m-%dT%H:%M:%SZ")


def _parse_stamp(text):
    try:
        return datetime.strptime(text, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)
    except (TypeError, ValueError):
        return None


def _stamp_as_written(text):
    """Whether text is a time exactly as _stamp writes it: strptime also takes one without its leading zeros, which
    the engine refuses, as it does the first second of the year 1, Go's zero time (internal/event parseFlexStamp)."""
    moment = _parse_stamp(text)
    return moment is not None and moment != datetime.min.replace(tzinfo=timezone.utc) and _stamp(moment) == text


def _strict_stamp(text):
    moment = _parse_stamp(text)
    if not isinstance(text, str) or moment is None:
        raise ValueError("a time")
    return moment


def read_chain(engine_log_path):
    """(approved_at, snapshots) of the chain of runs: the first run's approval time, the starting book's cutoff, and
    [(as_of, net liquidation, currency)] of every committed account snapshot, in time order. Net liquidation is
    the stated integer or the float's shortest decimal. _equity_before checks the chosen integer basis (ADR 0019).

    StatementRefused for an account snapshot at a version the reader does not know (ADR 0015: a version is read
    only as it is stated, never skipped as if absent), one without what the reader needs, or a chain that ends
    without a first run's approval stating the starting book."""
    found, first = [], None
    for path, groups, approval in run_chain(engine_log_path):
        # The walk ends at the first run, whose approval names no run before it and states the starting book; a
        # fresh run's approval may restate a book, but its time is not the first book's.
        first = None
        for group in groups:
            for _, kind, envelope in group:
                if kind != LOG_INPUT:
                    continue
                if (envelope["type"] == RUN_APPROVED and isinstance(approval, dict)
                        and approval.get("previous_log") == "" and isinstance(approval.get("starting_book"), dict)):
                    first = (path, envelope)
                if envelope["type"] != ACCOUNT_SNAPSHOT[0]:
                    continue
                if envelope["schema_version"] not in ACCOUNT_SNAPSHOT_VERSIONS:
                    raise StatementRefused("the account snapshot {} in {} is at version {}, which this reader does not "
                                           "read (it reads versions {})".format(
                                               envelope["id"], path, envelope["schema_version"],
                                               " and ".join(map(str, ACCOUNT_SNAPSHOT_VERSIONS))))
                payload = envelope["payload"]
                as_of = _parse_stamp(payload.get("as_of")) if isinstance(payload, dict) else None
                value = payload.get("net_liquidation") if isinstance(payload, dict) else None
                if (as_of is None or not (type(value) is int or _number(value)) or value <= 0
                        or not isinstance(payload.get("currency"), str)):
                    raise StatementRefused("the account snapshot {} in {} has no as-of time, positive net "
                                           "liquidation and currency".format(envelope["id"], path))
                found.append((as_of, value if isinstance(value, int) else _stated(value), payload["currency"]))
    if first is None:
        raise StatementRefused("the chain of runs from {} ends without a first run's approval stating the starting "
                               "book, so the first book's time is not known".format(engine_log_path))
    path, envelope = first
    approved_at = None
    if envelope["schema_version"] in FIRST_RUN_APPROVAL_VERSIONS and isinstance(
            envelope["payload"].get("approved_at"), str):
        try:
            approved_at = datetime.fromisoformat(envelope["payload"]["approved_at"].replace("Z", "+00:00"))
        except ValueError:
            approved_at = None
    if approved_at is None or approved_at.tzinfo is None:
        raise StatementRefused("the first run's approval in {} (the starting book) has no approved_at time at version "
                               "{}".format(path, " or ".join(map(str, FIRST_RUN_APPROVAL_VERSIONS))))
    try:
        approved_at.astimezone(NEW_YORK)
    except OverflowError:
        # Every step compares with the approval's New York day, so an
        # approval without one is refused here, never raised (fail closed, AGENTS.md).
        raise StatementRefused("the first run's approval in {} (the starting book) has an approved_at time with "
                               "no New York day".format(path)) from None
    return approved_at, sorted(found)


def _number(value):
    """Whether value is a finite int or float, never a bool. An int too large for a float is refused, never raised,
    so a damaged file is refused by its own reader (ADR 0019, amended 2026-12-12: a refused dividends file sets
    aside the dividends alone)."""
    try:
        return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)
    except OverflowError:
        return False


def _exactly_written(figure):
    """Whether a Decimal figure (an amount IBKR states or an equity the reader computes) equals its float's
    shortest round-trip decimal, as the engine reads it (internal/event DecimalRat). Refuse nonfinite figures,
    underflow (1e-400 written 0.0) and lost digits (1.0049999999999999 written 1.005). The engine could not
    distinguish the rounded figure from another (ADR 0019, "Quantities and unexplained cash residuals both
    have zero tolerance")."""
    return figure.is_finite() and _stated(figure) == figure


def _stated(number):
    """The decimal a ledger's JSON number states: the shortest round-trip decimal of the float it reads as
    (internal/event DecimalRat), so a record written as 1.005 compares equal to IBKR's 1.0050 and never to its
    1.0049999999999999."""
    return Decimal(repr(float(number)))


def _is_close_stamp(moment):
    """Whether moment is its New York session's official close (4 p.m., 1 p.m. on an early close), the as-of a close
    snapshot is stamped with (snapshot.py; ADR 0019, amended 2026-10-18), by the adapter's NYSE calendar."""
    local = moment.astimezone(NEW_YORK)
    try:
        if not nyse_calendar.is_trading_day(local.date()):
            return False
        return local == nyse_calendar.session_close(local.date())
    except nyse_calendar.OutOfRange:
        raise StatementRefused("the snapshot as of {} is in a year the NYSE calendar does not hold, so whether it is "
                               "a close is not known".format(_stamp(moment))) from None


def _after_the_close(moment):
    """Whether moment is at or after its New York session's official close, or on a day with no session: the day's
    business is then before it, by the adapter's NYSE calendar."""
    local = moment.astimezone(NEW_YORK)
    try:
        if not nyse_calendar.is_trading_day(local.date()):
            return True
        return local >= nyse_calendar.session_close(local.date())
    except nyse_calendar.OutOfRange:
        raise StatementRefused("the first run's approval at {} is in a year the NYSE calendar does not hold, so "
                               "whether it came after that session's close is not known".format(_stamp(moment))
                               ) from None


def _held_until(snapshot_as_of):
    """The moment up to which a snapshot's net liquidation holds every transfer: a close snapshot is read after the
    close, so it holds the rest of its New York day; any other reading holds what came before it."""
    if not _is_close_stamp(snapshot_as_of):
        return snapshot_as_of
    day = snapshot_as_of.astimezone(NEW_YORK).date() + timedelta(days=1)
    return datetime.combine(day, clock(0), tzinfo=NEW_YORK).astimezone(timezone.utc)


def cost_counted_from(start, at):
    """The moment from which a window starting at start counts a cost dated at: this reader stamps a cost IBKR dates
    by day alone at 00:00 New York on its day (_flex_time), but IBKR posts it with that day's end-of-day processing,
    after any reading during the day, so a cost stamped at a New York midnight counts from the start of start's New
    York day, after a basis stamped at its reading time on its day (a withheld post-close reading, a starting book
    stated at an approval). A close-stamped basis holds the rest of its day (_held_until is the next midnight), so
    its day's cost stays in it (ADR 0019, amended 2026-12-04, "A cost dated by day alone"; the engine's
    reconcile.countedFrom)."""
    local = at.astimezone(NEW_YORK)
    if (local.hour, local.minute, local.second, local.microsecond) != (0, 0, 0, 0):
        return start
    return datetime.combine(start.astimezone(NEW_YORK).date(), clock(0), tzinfo=NEW_YORK).astimezone(timezone.utc)


def _interval(snapshots, at):
    """(snapshot, basis) a transfer at the moment at takes its equity before from: the last snapshot before it (basis
    None), that day's close snapshot (SAME_DAY_SNAPSHOT_LESS_AMOUNT), or with neither the first after it
    (NEXT_SNAPSHOT_LESS_AMOUNT; snapshot None when there is none yet)."""
    before = [s for s in snapshots if s[0] < at]
    # A transfer at the close's own second is after it, as one later that evening is.
    before += [s for s in snapshots if s[0] == at and _is_close_stamp(s[0])]
    if before:
        snapshot = before[-1]
        if _is_close_stamp(snapshot[0]) and snapshot[0].astimezone(NEW_YORK).date() == at.astimezone(NEW_YORK).date():
            return snapshot, SAME_DAY_SNAPSHOT_LESS_AMOUNT
        return snapshot, None
    after = [s for s in snapshots if s[0] >= at]  # none is the close at at's own second
    return (after[0] if after else None), NEXT_SNAPSHOT_LESS_AMOUNT


def _equity_before(snapshots, transfers, posting):
    """(equity before posting, its currency, basis) from snapshots and transfers [(as_of, transaction ID, amount)];
    StatementRefused when no snapshot is committed yet or the calculation cannot be made exactly
    (docs/manual/reconciliation.md, "The equity before a transfer")."""
    key = (posting.as_of, posting.transaction_id)
    day = posting.as_of.astimezone(NEW_YORK).date()
    snapshot, basis = _interval(snapshots, posting.as_of)
    if snapshot is None:
        raise StatementRefused("transfer {}, dated {}, is after the first run's approval, but no close snapshot is "
                               "committed yet to give the equity before it; the first reading after the first close "
                               "snapshot writes it".format(posting.transaction_id, _stamp(posting.as_of)))
    as_of, value, currency = snapshot
    if isinstance(value, int):
        # Equal to its float is not enough: the engine reads the float's shortest decimal (_exactly_written).
        if not _number(value) or float(value) != value or not _exactly_written(Decimal(value)):
            raise StatementRefused("transfer {} cannot use the snapshot's net liquidation of {} {} exactly".format(
                posting.transaction_id, value, currency))
        value = Decimal(value)
    if basis == SAME_DAY_SNAPSHOT_LESS_AMOUNT:
        # At or after the close: that day's close snapshot, read later, already holds it.
        amounts = (amount for at, ident, amount in transfers
                   if (at, ident) >= key and at >= as_of and at.astimezone(NEW_YORK).date() == day)
    elif basis is None:
        amounts = (amount for at, ident, amount in transfers if at >= _held_until(as_of) and (at, ident) < key)
    else:
        amounts = (amount for at, ident, amount in transfers if (at, ident) >= key and at < _held_until(as_of))
    # Keep every digit through both the sum and the snapshot adjustment (ADR 0019, zero tolerance).
    try:
        with localcontext() as exact:
            exact.prec = MAX_PREC
            exact.traps[Inexact] = exact.traps[Overflow] = exact.traps[InvalidOperation] = True
            total = sum(amounts, Decimal(0))
            equity = value + total if basis is None else value - total
    except ArithmeticError:
        raise StatementRefused("cannot calculate the equity before transfer {} of {} {} exactly".format(
            posting.transaction_id, posting.amount, posting.currency)) from None
    return equity, currency, basis


def _record(posting, equity, currency, basis, note=None):
    payload = {"as_of": _stamp(posting.as_of), "amount": float(posting.amount), "equity_before": float(equity),
               "currency": currency, "transaction_id": posting.transaction_id}
    if basis is not None:
        payload["equity_before_basis"] = basis
    record = {"id": ID_PREFIX + posting.transaction_id, "type": CASH_MOVEMENT[0], "schema_version": CASH_MOVEMENT[1],
              "event_time": payload["as_of"], "source": SOURCE, "payload": payload}
    if note is not None:
        record["note"] = note
    return record


def _positive_equity_after(equity, amount):
    """Whether equity stays finite and positive in float64 (ADR 0007, internal/event CashMovementPayload.Validate)."""
    after = float(equity) + float(amount)
    return math.isfinite(after) and after > 0


def _ledger_number(text, parse=float):
    """Read a ledger number only at its stated value (ADR 0019, zero tolerance; internal/event checkJSONDecimal).

    Bound the token before parsing it. Keep integers (including schema_version) as integers.
    None fails the field check but lets read_ledger name the transfer on the refused line.
    """
    if len(text) > MAX_JSON_DECIMAL_LENGTH:
        return None
    # The written exponent, not the value's: a zero such as 0e-401 is refused too.
    exponent = text.lower().partition("e")[2]
    if exponent and abs(int(exponent)) > MAX_JSON_DECIMAL_EXPONENT:
        return None
    try:
        figure = Decimal(text)
    except InvalidOperation:
        return None
    return parse(text) if _exactly_written(figure) else None


def _payload_as_written(payload):
    """Whether payload holds the fields _record writes, each of the type it writes: a transaction ID
    (_own_transaction_id), an as-of stamp, a finite non-zero amount, a finite positive equity before that the amount
    leaves positive, a three-letter currency, and a named basis or none (internal/event DecodeFlexLedgerLine).

    Invariant: payload comes from _ledger_record, whose number reader (_ledger_number) has already refused an
    amount or equity not written exactly; _number here checks type and finiteness only."""
    fields = set(payload) - set(OPTIONAL_PAYLOAD_FIELDS)
    if fields != set(PAYLOAD_FIELDS):
        return False
    amount, equity = payload["amount"], payload["equity_before"]
    return (_own_transaction_id(payload["transaction_id"])
            and _stamp_as_written(payload["as_of"])
            and _number(amount) and amount != 0 and _number(equity) and equity > 0
            and _positive_equity_after(equity, amount)
            and isinstance(payload["currency"], str) and re.fullmatch(r"[A-Z]{3}", payload["currency"]) is not None
            and payload.get("equity_before_basis", BASES[0]) in BASES)


def _ledger_record(line):
    """The JSON value on line, one line of the cash, costs or dividends ledger, or None when it is not JSON, an
    object in it states a field twice (stated_once), or a string in it holds half a surrogate pair alone: none is a
    record as this reader writes it. The engine would read the half as U+FFFD, so an ID holding one would be another
    ID there (internal/event flexTextAsWritten)."""
    try:
        record = json.loads(line, object_pairs_hook=stated_once, parse_float=_ledger_number,
                            parse_int=lambda text: _ledger_number(text, int))
        # Python keeps the half, which has no UTF-8 form: UnicodeEncodeError is a ValueError.
        json.dumps(record, ensure_ascii=False).encode("utf-8")
        return record
    except (ValueError, RecursionError):
        return None


def _is_kind(record, kind):
    """Whether record is of kind, its (type, schema version), from SOURCE. The version must be an integer as written:
    Python counts 1.0 and true equal to 1, and the engine refuses both."""
    return type(record["schema_version"]) is int and (
        record["type"], record["schema_version"], record["source"]) == kind + (SOURCE,)


def read_ledger(path):
    """{record ID: record} of the ledger at path ({} when it does not exist); StatementRefused when one line is not
    a record as this reader writes it."""
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.read().split("\n")
    except FileNotFoundError:
        return {}
    except OSError as err:
        raise StatementRefused("the ledger {} cannot be read: {}".format(path, err.strerror or err)) from None
    except UnicodeDecodeError:
        raise StatementRefused("the ledger {} is not UTF-8 text, so not as this reader writes it; it is never "
                               "appended to until it is put back".format(path)) from None
    if lines[-1] != "":
        raise StatementRefused("the ledger {} does not end with a whole line".format(path))
    records = {}
    for n, line in enumerate(lines[:-1], 1):
        record = _ledger_record(line)
        payload = record.get("payload") if isinstance(record, dict) else None
        if (not isinstance(record, dict) or set(record) - set(OPTIONAL_RECORD_FIELDS) != set(RECORD_FIELDS)
                or record.get("note", NOTES[0]) not in NOTES
                or not _is_kind(record, CASH_MOVEMENT)
                or not isinstance(payload, dict) or not _payload_as_written(payload)
                or record["id"] != ID_PREFIX + payload["transaction_id"] or record["id"] in records
                or record["event_time"] != payload["as_of"]):
            ident = payload.get("transaction_id") if isinstance(payload, dict) else None
            transfer = " (transfer {})".format(ident) if _own_transaction_id(ident) else ""
            raise StatementRefused("the ledger {} line {} is not a cash movement as this reader writes it{}; it is "
                                   "never appended to until it is put back".format(path, n, transfer))
        records[record["id"]] = record
    return records


def _after_approval(posting, approved_at, resolutions):
    """(after, resolved) for posting against the first run's approval (ADR 0027, starting-book amendment), or None
    when it cannot be told: dated at or after the approval is after it; dated by day alone on the approval's New York
    day is after it when the approval came before that session's close (the book the owner read then cannot hold
    it), and otherwise on the side the owner recorded in resolutions (resolved), or not known. A recorded decision
    the statement now contradicts (the transfer is dated otherwise than when it was decided) is StatementRefused:
    the owner's word and IBKR's date cannot both stand."""
    decision = resolutions.get(posting.transaction_id)
    if posting.as_of >= approved_at:
        after, ambiguous = True, False
    elif not (posting.dated_only and posting.as_of.astimezone(NEW_YORK).date()
              == approved_at.astimezone(NEW_YORK).date()):
        after, ambiguous = False, False
    elif not _after_the_close(approved_at):
        after, ambiguous = True, False
    else:
        after, ambiguous = None, True
    if ambiguous:
        return None if decision is None else (decision == AFTER_APPROVAL, True)
    if decision is not None and (decision == AFTER_APPROVAL) != after:
        raise StatementRefused(
            "transfer {} was recorded by the owner as {}, but IBKR now dates it {}, {} the first run's approval at "
            "{}; nothing is written. Tell the developer (docs/manual/reconciliation.md)".format(
                posting.transaction_id, decision, _stamp(posting.as_of), "after" if after else "before",
                _stamp(approved_at)))
    return after, False


def _written_first(snapshots, written, posting):
    """The note for posting when it falls in the window a record already written counts in its figure (see the
    module; _equity_before), else None."""
    key = (posting.as_of, posting.transaction_id)
    day = posting.as_of.astimezone(NEW_YORK).date()
    for at, ident, _ in written:
        snapshot, basis = _interval(snapshots, at)
        if snapshot is None:
            continue
        theirs = (at, ident)
        if basis is None:
            inside = key < theirs and posting.as_of >= _held_until(snapshot[0])
        elif basis == SAME_DAY_SNAPSHOT_LESS_AMOUNT:
            inside = key > theirs and posting.as_of >= snapshot[0] and day == at.astimezone(NEW_YORK).date()
        else:
            inside = key > theirs and posting.as_of < _held_until(snapshot[0])
        if inside:
            return LATER_WRITTEN_FIRST if theirs > key else EARLIER_WRITTEN_FIRST
    return None


def new_movements(statement, ledger, approved_at, snapshots, resolutions=None):
    """(records to write, transfers not written as in the first book and why, IDs of transfers dated by day alone on
    the approval's day taken as after it, IDs of transfers placed by the owner's resolutions): each transfer of
    statement not yet in ledger and after the first run's approval (_after_approval); AmbiguousTransfer naming each
    one whose side is not known, StatementRefused when one cannot be written."""
    resolutions = resolutions or {}
    transfers = sorted((p for p in statement.postings if p.kind == TRANSFER), key=lambda p: (p.as_of, p.transaction_id))
    known = {r["payload"]["transaction_id"]: (_parse_stamp(r["payload"]["as_of"]), r["payload"]["transaction_id"],
                                              _stated(r["payload"]["amount"]))
             for r in ledger.values()}
    already = sorted(known.values())
    sides = {p.transaction_id: _after_approval(p, approved_at, resolutions) for p in transfers
             if p.transaction_id not in known}
    unknown = [p for p in transfers if p.transaction_id in sides and sides[p.transaction_id] is None]
    if unknown:
        raise AmbiguousTransfer(
            "the first run was approved at {}, after that session's close, and IBKR dates {} by that day alone, so "
            "whether the starting book holds it is not known. Nothing is written. Check in IBKR when it was made, "
            "then record which side it is on: {} (docs/manual/reconciliation.md)".format(
                _stamp(approved_at),
                "; ".join("transfer {} of {} {}".format(p.transaction_id, p.amount, p.currency) for p in unknown),
                "; ".join("--resolve {0}={1} (the book you stated holds it) or --resolve {0}={2}".format(
                    p.transaction_id, IN_FIRST_BOOK, AFTER_APPROVAL) for p in unknown)),
            ids=[p.transaction_id for p in unknown])
    for posting in transfers:
        if posting.transaction_id in sides and sides[posting.transaction_id][0]:
            # A later transfer can enter an earlier one's equity (reconciliation.md, "The equity before a transfer").
            if posting.amount == 0:
                raise StatementRefused("transfer {} is of nothing".format(posting.transaction_id))
            if not _exactly_written(posting.amount):
                raise StatementRefused("the cash ledger cannot record the amount of transfer {} ({} {}) exactly".format(
                    posting.transaction_id, posting.amount, posting.currency))
            known[posting.transaction_id] = (posting.as_of, posting.transaction_id, posting.amount)
    moved = sorted(known.values())
    written, skipped, date_only, resolved = [], [], [], []
    for posting in transfers:
        recorded = ledger.get(ID_PREFIX + posting.transaction_id)
        if recorded is not None:
            stated = recorded["payload"]
            if (_stated(stated["amount"]) != posting.amount or stated["currency"] != posting.currency
                    or stated["as_of"] != _stamp(posting.as_of)):
                raise StatementRefused(
                    "transaction {} is in the ledger as {} {} on {}, but IBKR now states {} {} on {}; the ledger is "
                    "not changed (docs/manual/reconciliation.md)".format(
                        posting.transaction_id, stated["amount"], stated["currency"], stated["as_of"],
                        posting.amount, posting.currency, _stamp(posting.as_of)))
            continue
        after, by_owner = sides[posting.transaction_id]
        if by_owner:
            resolved.append(posting.transaction_id)
        if not after:
            skipped.append((posting.transaction_id, "recorded by the owner as in the starting book" if by_owner else
                            "dated {}, before the first run's approval at {}, so it is in the starting book".format(
                                _stamp(posting.as_of), _stamp(approved_at))))
            continue
        if RESTATED in posting.transaction_id:
            # A cost's restatement could have the same record ID, and the engine journals both ledgers by record ID.
            raise StatementRefused("transfer {} has a transaction ID holding {!r}, which marks a restatement's record "
                                   "(docs/manual/reconciliation.md)".format(posting.transaction_id, RESTATED))
        equity, currency, basis = _equity_before(snapshots, moved, posting)
        if currency != posting.currency:
            raise StatementRefused("transfer {} is in {}, but the account's net liquidation is in {}".format(
                posting.transaction_id, posting.currency, currency))
        if not _exactly_written(equity):
            raise StatementRefused("the cash ledger cannot record the equity before transfer {} ({} {}) exactly".format(
                posting.transaction_id, equity, currency))
        if equity <= 0 or not _positive_equity_after(equity, posting.amount):
            raise StatementRefused("transfer {} of {} with equity before it of {} requires finite equity above zero "
                                   "before and after".format(posting.transaction_id, posting.amount, equity))
        if posting.as_of < approved_at and not by_owner:
            date_only.append(posting.transaction_id)
        written.append(_record(posting, equity, currency, basis, _written_first(snapshots, already, posting)))
    return written, skipped, date_only, resolved


def costs_path(ledger_path):
    """The costs ledger beside the cash ledger at ledger_path: the same folder, so the unit's one writable folder
    holds it."""
    return os.path.join(os.path.dirname(ledger_path), COSTS_NAME)


def _own_transaction_id(value):
    """Whether value is a transaction ID a cash, costs or dividends record can state: text, not empty, and not
    holding RESTATED, at which the engine splits a restatement's record ID (internal/event FlexCostID), so it
    refuses a ledger holding one. Recorded lines and the cash ledger are read by this test alone; a new cost is
    held to the wider COST_ID_REFUSED rule before it is written (_checked_cost)."""
    return isinstance(value, str) and bool(value) and RESTATED not in value


def _cost_as_written(payload, restatement=False):
    """Whether payload holds the fields _cost_record writes, each of the type it writes: a cost kind, a finite
    amount (non-zero unless it is a restatement, which reverses the earlier amount), a three-letter currency, an
    as-of stamp and a transaction ID (_own_transaction_id; internal/event CostPayload)."""
    return (set(payload) == set(COST_PAYLOAD_FIELDS) and payload["kind"] in COST_KINDS
            and _number(payload["amount"]) and (restatement or payload["amount"] != 0)
            and isinstance(payload["currency"], str) and re.fullmatch(r"[A-Z]{3}", payload["currency"]) is not None
            and _stamp_as_written(payload["as_of"])
            and _own_transaction_id(payload["transaction_id"]))


def read_costs(path):
    """{record ID: record} of the costs ledger at path ({} when it does not exist); StatementRefused when one line is
    not a cost as this reader writes it."""
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.read().split("\n")
    except FileNotFoundError:
        return {}
    except OSError as err:
        raise StatementRefused("the costs ledger {} cannot be read: {}".format(path, err.strerror or err)) from None
    except UnicodeDecodeError:
        raise StatementRefused("the costs ledger {} is not UTF-8 text, so not as this reader writes it; it is never "
                               "appended to until it is put back".format(path)) from None
    if lines[-1] != "":
        raise StatementRefused("the costs ledger {} does not end with a whole line".format(path))
    records, restated = {}, {}
    for n, line in enumerate(lines[:-1], 1):
        record = _ledger_record(line)
        payload = record.get("payload") if isinstance(record, dict) else None
        if (not isinstance(record, dict) or set(record) - set(OPTIONAL_RECORD_FIELDS) != set(RECORD_FIELDS)
                or not _is_kind(record, COST)
                or not isinstance(payload, dict)
                or not _cost_as_written(payload, ID_PREFIX + str(payload.get("transaction_id")) in records)
                or record["event_time"] != payload["as_of"]
                or not _cost_id_as_written(record, records, restated)):
            raise StatementRefused("the costs ledger {} line {} is not a cost as this reader writes it; it is never "
                                   "appended to until it is put back".format(path, n))
        key = ID_PREFIX + payload["transaction_id"]
        if key in records:
            restated[key] = restated.get(key, 0) + 1
            record = dict(record, restatements=restated[key])
        records[key] = record
    return records


def _cost_id_as_written(record, records, restated):
    """Whether record's ID and note are as the reader writes them, after records (the latest record of each cost
    so far) and restated (how many times each was restated): the cost's own ID, no note, for a cost not yet
    recorded; or its next restatement's ID (RESTATED), with a note naming the value it replaces."""
    key = ID_PREFIX + record["payload"]["transaction_id"]
    if key not in records:
        return record["id"] == key and "note" not in record
    return (record["id"] == key + RESTATED + str(restated.get(key, 0) + 1)
            and isinstance(record.get("note"), str) and record["note"].startswith(RESTATED_NOTE))


def _cost_record(posting, restates=None):
    """The costs record of posting; with restates, the latest record of the same cost, posting's restatement of it
    (RESTATED)."""
    payload = {"kind": posting.kind, "amount": float(posting.amount), "currency": posting.currency,
               "as_of": _stamp(posting.as_of), "transaction_id": posting.transaction_id}
    record = {"id": ID_PREFIX + posting.transaction_id, "type": COST[0], "schema_version": COST[1],
              "event_time": payload["as_of"], "source": SOURCE, "payload": payload}
    if restates is not None:
        was = restates["payload"]
        record["id"] += RESTATED + str(restates.get("restatements", 0) + 1)
        record["note"] = "{}{} {} {} on {}, now {} {} {} on {}".format(
            RESTATED_NOTE, was["kind"], was["amount"], was["currency"], was["as_of"], payload["kind"],
            payload["amount"], payload["currency"], payload["as_of"])
    return record


def _pending_postings(postings, ledger, approved_at, kinds, skipped):
    """New or changed rows in posting order, including rows that may be refused (ADR 0019, 2027-01-01).
    Keep the IDs of pre-approval costs or unattributed withholding for the corresponding step's report."""
    first_day = approved_at.astimezone(NEW_YORK).date()
    for posting in sorted((p for p in postings if p.kind in kinds),
                          key=lambda p: (p.as_of, p.transaction_id)):
        recorded = ledger.get(ID_PREFIX + posting.transaction_id)
        if recorded is not None:
            stated = recorded["payload"]
            # Compare IBKR's digits exactly, so an inexact restatement is never read as unchanged.
            if posting.kind in COST_KINDS:
                if (_stated(stated["amount"]) == posting.amount and stated["currency"] == posting.currency
                        and stated["as_of"] == _stamp(posting.as_of) and stated["kind"] == posting.kind):
                    continue
            elif (_stated(stated["cash_amount"]) == posting.amount and stated["currency"] == posting.currency
                  and stated["effective_at"] == _stamp(posting.as_of) and stated["posting"] == posting.kind
                  and stated["symbol"] == posting.symbol):
                continue
        elif posting.kind == DIVIDEND and not posting.symbol.strip():
            # A dividend always names its security, so a new one with no symbol is pending whatever its day or
            # amount, and refused in its step (_dividend_record); checked before the pre-approval and zero skips
            # (ADR 0019, note of 2027-01-01).
            pass
        elif posting.as_of.astimezone(NEW_YORK).date() < first_day:
            if posting.kind in COST_KINDS:
                skipped.append(posting.transaction_id)
            continue
        elif posting.kind in COST_KINDS and COST_ID_REFUSED in posting.transaction_id:
            # Pending whatever its amount, so _checked_cost refuses it before the zero skip (ADR 0019, note of
            # 2027-01-01).
            pass
        elif posting.kind in DIVIDEND_POSTINGS and not _own_transaction_id(posting.transaction_id):
            # Keep reserved IDs pending for both refusal and the coverage hold, even at zero or without
            # a symbol (ADR 0019, note of 2027-01-01).
            pass
        elif posting.kind == WITHHOLDING_TAX and not posting.symbol.strip() and _exactly_written(posting.amount):
            skipped.append(posting.transaction_id)
            continue
        elif posting.amount == 0:
            continue
        yield posting, recorded


def new_costs(statement, costs, approved_at):
    """(records to write, IDs of costs before the first run's approval day not written, restatements): each
    commission, fee and broker interest posting of statement not yet in costs, in time order. A posting costs
    already holds is compared with what IBKR now states (the latest record of it), and where they differ its
    restatement record (RESTATED) is among the restatements instead: the ledger's records are never changed.
    A pending cost, new or a restatement, whose transaction ID contains COST_ID_REFUSED is StatementRefused whatever
    its amount, zero included, so it is set aside with coverage held back (ADR 0019, note of 2027-01-01)."""
    written, before, restatements = [], [], []
    for posting, recorded in _pending_postings(statement.postings, costs, approved_at, COST_KINDS, before):
        if recorded is None:
            written.append(_checked_cost(posting))
        else:
            restatements.append(_checked_cost(posting, restates=recorded))
    return written, before, restatements


def _checked_cost(posting, restates=None):
    """The cost record, once its JSON number is exactly IBKR's amount (_exactly_written), and it passes
    the test read_costs applies to every line (_cost_as_written); StatementRefused naming the transaction
    otherwise, so a cost the ledger cannot hold exactly (or a new cost of nothing) is set aside with its reason and
    never appended as a line both readers then refuse, or as a figure other than IBKR's."""
    record = _cost_record(posting, restates)
    if COST_ID_REFUSED in posting.transaction_id:
        raise StatementRefused("cost {} is stated as {} {}, which is not a cost this reader can write: its "
                               "transaction ID contains {!r}, so the engine could read its record, first or a "
                               "correction, as a restatement and refuse the whole costs ledger; nothing is written "
                               "for it{}".format(posting.transaction_id, posting.amount, posting.currency,
                                                 COST_ID_REFUSED, _recorded_said(record)))
    if not _exactly_written(posting.amount):
        raise AmountRefused("cost {} is stated as {} {}, which is not a cost this reader can write exactly "
                            "as a JSON number. Nothing is written for it{}".format(
                                posting.transaction_id, posting.amount, posting.currency, _recorded_said(record)))
    if not _cost_as_written(record["payload"], restates is not None):
        raise StatementRefused("cost {} is stated as {} {}, which is not a cost this reader can write (a finite "
                               "amount its JSON number holds exactly, non-zero unless a restatement, and a "
                               "transaction ID not holding {!r}); nothing is written for it{}".format(
                                   posting.transaction_id, posting.amount, posting.currency,
                                   RESTATED, _recorded_said(record)))
    return record


def _recorded_said(record):
    """For a restatement record, the line already recorded (its note's "was" part, up to ", now "), so a refusal
    names it beside IBKR's own figure; never the note's "now" part, which is the figure as written, rounded for
    exactly the amounts refused; "" for a new record."""
    return " (recorded: {})".format(record["note"][len(RESTATED_NOTE):].split(", now ")[0]) if "note" in record else ""


def _write_whole(path, text, *, opener=None):
    """text at path, whole or not at all: a temporary file beside it, flushed, then renamed over it.
    A custom opener may ignore the flags open passes (O_TRUNC among them), so it must create
    the temporary file new, as the Account Capabilities opener does with O_EXCL.
    """
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8", opener=opener) as f:
        f.write(text)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)
    _sync_directory(os.path.dirname(os.path.abspath(path)))


def _sync_directory(folder):
    """The folder's entries made durable: a file renamed into it or removed from it stays so after a crash."""
    directory = os.open(folder, os.O_RDONLY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def _line(record):
    return json.dumps(record, separators=(",", ":"), allow_nan=False) + "\n"


def read_coverage(path, *, cash=True):
    """{"from_date", "covered_to"} kept at path, including any reduction for a refused row (None if absent);
    StatementRefused when the file is not as this reader writes it. Only cash leaves unreadable coverage
    in place (docs/manual/reconciliation.md, "What can go wrong")."""
    advice = "; leave the file unchanged and tell the developer" if cash else ""
    try:
        with open(path, encoding="utf-8") as f:
            text = f.read()
    except FileNotFoundError:
        return None
    except OSError as err:
        raise StatementRefused("the coverage file {} cannot be read: {}{}".format(
            path, err.strerror or err, advice)) from None
    except UnicodeDecodeError:
        raise StatementRefused("the coverage file {} is not UTF-8 text, so the days the last reading covered are not "
                               "known{}".format(path, advice)) from None
    try:
        coverage = json.loads(text, object_pairs_hook=stated_once)
    except (ValueError, RecursionError):
        coverage = None
    if (not isinstance(coverage, dict) or set(coverage) != set(COVERAGE_FIELDS)
            or not all(isinstance(coverage[k], str) and _flex_day(coverage[k]) not in (None, date.max)
                       for k in COVERAGE_FIELDS)):
        raise StatementRefused("the coverage file {} is not as this reader writes it, so the days the last reading "
                               "covered are not known{}".format(path, advice))
    return coverage


def _day_text(day):
    return day.isoformat().replace("-", "")


def _session_before(day):
    """The last NYSE session before day, by the adapter's calendar."""
    day -= timedelta(days=1)
    while not nyse_calendar.is_trading_day(day):
        day -= timedelta(days=1)
    return day


def _check_coverage(statement, coverage, approved_at, today):
    """CoverageGap when statement starts later than the day after coverage's covered_to,
    or, with no coverage kept, later than the New York day of the first run's approval at approved_at;
    or when statement ends more than one NYSE session before the last session before today (the New York day of
    the reading), a custom period left in place, whose transfers after its end would be in no statement. IBKR's
    last day for Last 30 Calendar Days is yesterday's date or the last business day: both pass."""
    last = _flex_day(statement.to_date)
    try:
        latest = _session_before(today)
        earliest = _session_before(latest)
    except nyse_calendar.OutOfRange:
        raise StatementRefused("the reading's day, {}, is in a year the NYSE calendar does not hold, so whether the "
                               "statement is current is not known; every reading is refused until the calendar is "
                               "extended (adapter/marketdata/nyse_calendar.py, checked against NYSE's published "
                               "holidays and early closes) and the new build installed".format(_day_text(today))) \
            from None
    if last < earliest:
        raise CoverageGap(
            "the Flex statement ends on {}, but a current one ends on {} or the session before: transfers since "
            "are in no statement. Nothing is written; check the Flex query's period in Client Portal and set it "
            "back to Last 30 Calendar Days, start this reader once (docs/manual/reconciliation.md)".format(
                _day_text(last), _day_text(latest)))
    first = _flex_day(statement.from_date)
    if coverage is None:
        approval_day = approved_at.astimezone(NEW_YORK).date()
        if first > approval_day:
            raise CoverageGap(
                "the Flex statement starts on {}, but no earlier reading is kept (the first reading, or its coverage "
                "file lost) and the first run was approved on {}: a transfer between the two would be in no "
                "statement. Nothing is written; set the Flex query's period in Client Portal to a custom range "
                "from {}, start this reader once, then set it back (docs/manual/reconciliation.md)".format(
                    statement.from_date, _day_text(approval_day), _day_text(approval_day)))
        return
    reread = _flex_day(coverage["covered_to"]) + timedelta(days=1)
    if first > reread:
        raise _LateStart(statement.from_date, coverage["covered_to"], reread)


def read_resolutions(path):
    """{transaction ID: decision} the owner recorded, kept at path ({} when there is none); StatementRefused when
    the file is not as this reader writes it."""
    try:
        with open(path, encoding="utf-8") as f:
            text = f.read()
    except FileNotFoundError:
        return {}
    except OSError as err:
        raise StatementRefused("the resolutions file {} cannot be read: {}".format(path, err.strerror or err)) from None
    except UnicodeDecodeError:
        raise StatementRefused("the resolutions file {} is not UTF-8 text, so the owner's decisions on ambiguous "
                               "transfers are not known; put it back from a backup".format(path)) from None
    try:
        resolutions = json.loads(text)
    except ValueError:
        resolutions = None
    if (not isinstance(resolutions, dict)
            or not all(isinstance(k, str) and k.strip() == k and k and v in DECISIONS for k, v in resolutions.items())):
        raise StatementRefused("the resolutions file {} is not as this reader writes it, so the owner's decisions on "
                               "ambiguous transfers are not known; put it back from a backup".format(path))
    return resolutions


LOCK_WAIT = 10


def _status_of(ledger_path):
    """The status file beside ledger_path as a dict, or {} when there is none or it is not one."""
    try:
        with open(ledger_path + STATUS_SUFFIX, encoding="utf-8") as f:
            status = json.loads(f.read())
    except (OSError, ValueError):
        return {}
    return status if isinstance(status, dict) else {}


def record_resolutions(ledger_path, decisions, wait=LOCK_WAIT, sleep=time.sleep):
    """decisions ({transaction ID: IN_FIRST_BOOK or AFTER_APPROVAL}) added to the resolutions file beside
    ledger_path, under the ledger's lock (waited for at most wait seconds: StatementRefused when a reading holds it
    longer); StatementRefused, nothing recorded, when one would change a decision already recorded (a transfer
    written as after the approval stays so), names a transfer already in the ledger, or names one the last
    reading did not set aside as ambiguous (a decision no later reading would consult)."""
    path = ledger_path + RESOLUTIONS_SUFFIX
    with open(ledger_path + LOCK_SUFFIX, "a") as lock:
        waited = 0
        while True:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if waited >= wait:
                    raise StatementRefused("a reading is running, try again in a few minutes") from None
                sleep(1)
                waited += 1
        resolutions = read_resolutions(path)
        ledger = read_ledger(ledger_path)
        status = _status_of(ledger_path)
        waiting = status.get("ambiguous") if status.get("state") == "ambiguous-transfer" else None
        waiting = [i for i in waiting if isinstance(i, str)] if isinstance(waiting, list) else []
        for transaction_id, decision in sorted(decisions.items()):
            if decision not in DECISIONS:
                raise StatementRefused("{} is not a decision ({} or {})".format(decision, IN_FIRST_BOOK,
                                                                                AFTER_APPROVAL))
            if resolutions.get(transaction_id, decision) != decision:
                raise StatementRefused("transfer {} is already recorded as {}; a recorded decision is never "
                                       "changed (docs/manual/reconciliation.md)".format(
                                           transaction_id, resolutions[transaction_id]))
            if ID_PREFIX + transaction_id in ledger:
                raise StatementRefused("transfer {} is already journalled as {}{}; a decision now would change "
                                       "nothing (docs/manual/reconciliation.md)".format(
                                           transaction_id, ID_PREFIX, transaction_id))
            if transaction_id not in waiting and resolutions.get(transaction_id) != decision:
                raise StatementRefused(
                    "the reader is {}; transfer {} is not one it set aside as ambiguous, so a decision on it would "
                    "never be consulted (docs/manual/reconciliation.md)".format(
                        "waiting on a decision for " + ", ".join(waiting) if waiting
                        else "not waiting on a decision", transaction_id))
        merged = dict(resolutions, **decisions)
        if merged != resolutions:
            _write_whole(path, json.dumps(merged, sort_keys=True) + "\n")


def read_once(token, query_id, account_id, engine_log_path, ledger_path, get=_get, sleep=time.sleep,
              now=lambda: datetime.now(timezone.utc), err=None, trades_query_id=None, monotonic=time.monotonic,
              credentials="secrets file", dividends=False):
    """One reading (see the module): True when the statement was read, every new transfer written, every new cost
    written and the executions proof written read or none, False when the reader, its costs or its proof were set
    aside. Either way the status file beside ledger_path, the costs ledger's own beside it, and the executions proof,
    say which, and why. trades_query_id, when given, is the Trade Confirmation query the proof is read from.
    dividends is the dividends switch: on, each dividend and withholding-tax row is also recorded in the dividends
    file (ADR 0019, amended 2026-12-12) and the reading is True only if they were; off, the default, nothing of
    the dividends file is read or written, so every other file is exactly as without the switch."""
    def say(text):
        if err is not None:
            print(mask(text, token, account_id), file=err)

    def say_expiry(*results):
        # The failed-unit hook reads only the last line. Either query can report expiry
        # (docs/manual/reconciliation.md, "Flex token expiry"). Keep IBKR's text out of it.
        if any(result.get("code") == "1012" for result in results):
            say("flex: error 1012: " + TOKEN_EXPIRED)

    checked_at = _stamp(now())
    status_path = ledger_path + STATUS_SUFFIX
    costs_file = costs_path(ledger_path)
    coverage_path = ledger_path + COVERAGE_SUFFIX
    status = {"state": "read", "checked_at": checked_at}
    statement = approved_at = activity = rows = None
    closing = []  # the closing lines held until the observation is done; printed on every path
    # One pacer for every request of the reading, both queries' (IBKR's per-token rate).
    pacer = _Pacer(sleep, monotonic)
    with open(ledger_path + LOCK_SUFFIX, "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        # Said first, so a reading stopped part way (its unit's timeout, a kill) leaves "running" with its time,
        # never the previous reading's "read" (docs/manual/reconciliation.md, "The status file"). The costs say
        # theirs in their own step (_read_costs_once).
        # The proof is set aside first, so no stop from here on leaves the earlier one standing for this reading;
        # a proof that cannot be written never stops the cash reading (step 5 of the module).
        proof_unwritten = _write_proof(ledger_path, _unfinished_proof(checked_at, account_id), say)
        _write_whole(status_path, _running(checked_at))
        token_lock = _TokenLock(ledger_path, sleep, monotonic)
        # The token is let go however the reading ends (step 5 of the module).
        try:
            held, busy = token_lock.acquire()
            try:
                if not held:
                    raise FlexUnavailable(None, busy)
                coverage = read_coverage(coverage_path)
                resolutions = read_resolutions(ledger_path + RESOLUTIONS_SUFFIX)
                activity = _account_statement(fetch_statement(token, query_id, get=get, sleep=sleep, pacer=pacer),
                                              account_id)
                approved_at, snapshots = read_chain(engine_log_path)
                rows = _cash_rows(activity, account_id)
                statement = _cash_statement(activity, account_id, rows)
                # Costs need the statement and approval even if the cash ledger is refused (ADR 0019, 2026-12-04).
                ledger = read_ledger(ledger_path)
                _check_coverage(statement, coverage, approved_at, now().astimezone(NEW_YORK).date())
                written, skipped, date_only, resolved = new_movements(statement, ledger, approved_at, snapshots,
                                                                      resolutions)
                for transaction_id in resolved:
                    say("flex: transfer {} placed by the owner's recorded decision ({})".format(
                        transaction_id, resolutions[transaction_id]))
                for transaction_id, why in skipped:
                    say("flex: transfer {} not written: {}".format(transaction_id, why))
                for transaction_id in date_only:
                    say("flex: transfer {} is dated by day alone on the first run's approval day, so taken as after "
                        "the approval and written".format(transaction_id))
                out_of_order = [r for r in written if "note" in r]
                for record in out_of_order:
                    say("flex: transfer {} written with the note: {}".format(record["payload"]["transaction_id"],
                                                                            record["note"]))
                unknown = {}
                for posting in statement.postings:
                    if posting.kind == OTHER:
                        unknown[posting.ibkr_type] = unknown.get(posting.ibkr_type, 0) + 1
                for ibkr_type, count in sorted(unknown.items()):
                    say("flex: {} posting(s) of type {!r}, which the reader does not classify, not written".format(
                        count, ibkr_type))
                if written:
                    kept = ""
                    if ledger:
                        with open(ledger_path, encoding="utf-8") as f:
                            kept = f.read()
                    _write_whole(ledger_path, kept + "".join(_line(r) for r in written))
                # After the ledger: a reading stopped between the two leaves the period behind, which only asks the
                # next reading to cover more, and a transfer written twice is never possible (its ID is in the ledger).
                # The statement's last day is read again by the next one (see the module).
                covered_to = _covered_to(statement, coverage)
                _write_whole(coverage_path, json.dumps({"from_date": statement.from_date, "covered_to": covered_to},
                                                       sort_keys=True) + "\n")
                status.update(written=len(written), period=[statement.from_date, statement.to_date],
                              covered_to=covered_to, postings=len(statement.postings), in_first_book=len(skipped),
                              date_only_on_approval_day=len(date_only), resolved=len(resolved),
                              out_of_order=len(out_of_order), unknown_types=unknown)
                say("flex: read {} postings for {} to {}; wrote {} cash movement(s)".format(
                    len(statement.postings), statement.from_date, statement.to_date, len(written)))
                ok = True
            except (StatementRefused, FlexRejected, FlexUnavailable, ResolveRefused, OSError) as refused:
                # Each sets the reader aside, named; anything else is a defect and stops the command.
                status.update(_set_aside(refused, token, account_id, credentials))
                if isinstance(refused, AmbiguousTransfer):
                    status["ambiguous"] = sorted(refused.ids)
                say("flex: set aside: " + status["reason"])
                ok = False
            # The costs after the cash ledger and its period are final, and in their own step, so a cost IBKR
            # restates, a costs line not as written or a costs status that cannot be written never stops a transfer
            # being recorded (ADR 0019: a pending cash read becomes Degraded). The cash status is written after
            # them: the engine reads it before both ledgers, so a status saying "read" is never delivered with a
            # day's costs missing (ADR 0019, amended 2026-12-04).
            costs_status = _read_costs_once(statement, approved_at, status, costs_file, now, say, token, account_id,
                                            rows)
            try:
                _write_whole(costs_file + STATUS_SUFFIX, json.dumps(costs_status, sort_keys=True) + "\n")
            except OSError as unwritten:
                say("flex: the costs status cannot be written: " + str(unwritten))
                ok = False
            # The dividends after the costs and before the cash status, only with the switch on: the installed
            # engine never reads the dividends file (ADR 0019, amended 2026-12-12).
            if dividends:
                dividends_file = dividends_path(ledger_path)
                dividends_status = _read_dividends_once(statement, approved_at, status, dividends_file, now, say,
                                                        token, account_id, rows)
                try:
                    _write_whole(dividends_file + STATUS_SUFFIX, json.dumps(dividends_status, sort_keys=True) + "\n")
                except OSError as unwritten:
                    say("flex: the dividends status cannot be written: " + str(unwritten))
                    ok = False
                ok = ok and dividends_status["state"] == "read"
            try:
                _write_whole(status_path, json.dumps(status, sort_keys=True) + "\n")
            except OSError as unwritten:
                say("flex: the cash status cannot be written: " + str(unwritten))
                say_expiry(status)
                return False
            # Keep the proof and expiry lines last for the failed-unit hook, even though the observation
            # must wait for the final proof write (docs/manual/reconciliation.md, "Account Capabilities").
            # Every held line is printed, in order, even when a step below raises.
            try:
                if held:
                    proof = _read_executions_once(status, trades_query_id, token, account_id, get, sleep, now,
                                                  closing.append, pacer, credentials)
                else:
                    proof = {"state": PROOF_SET_ASIDE, "checked_at": checked_at, "account_id": account_id,
                             "code": None, "reason": busy}
                    closing.append("flex: executions proof set aside: " + busy)
            except BaseException:
                for line in closing:
                    say(line)
                closing.clear()
                raise
        finally:
            try:
                token_lock.release()
            except BaseException:
                for line in closing:
                    say(line)
                closing.clear()
                raise
        try:
            if _write_proof(ledger_path, json.dumps(proof, sort_keys=True) + "\n", closing.append) or proof_unwritten:
                ok = False
            if status["state"] == "read" and activity is not None:
                _observe_account_capabilities(activity, account_id, ledger_path, checked_at, say)
        finally:
            for line in closing:
                say(line)
        say_expiry(status, proof)
    return ok and costs_status["state"] == "read" and proof["state"] != PROOF_SET_ASIDE


def _read_executions_once(status, trades_query_id, token, account_id, get, sleep, now, say, pacer=None,
                          credentials="secrets file"):
    """The executions proof of this reading (step 5 of the module): from the Trade Confirmation query when one is
    named, asked for now; "none" when none is named. A refusal sets the proof aside alone."""
    proof = {"checked_at": status["checked_at"], "account_id": account_id}
    if not trades_query_id:
        proof.update(state=PROOF_NONE, reason="no Trade Confirmation query is named (TI_IBKR_FLEX_TRADES_QUERY_ID), so "
                                              "no execution is proven after a close: only a Trade Confirmation "
                                              "statement lists an evening's executions the next morning")
        say("flex: no executions proof: " + proof["reason"])
        return proof
    try:
        sleep(QUERY_GAP)
        fetched_at = now()
        day = fetched_at.astimezone(NEW_YORK).date()
        asked = (_day_text(day - timedelta(days=TRADES_DAYS)), _day_text(day))
        executions = parse_executions(fetch_statement(token, trades_query_id, get=get, sleep=sleep, period=asked,
                                                      pacer=pacer), account_id)
        if executions is None:
            raise StatementRefused("the trades query's statement has no Trade Confirmations (TradeConfirms) section; "
                                   "it must be a Trade Confirmation Flex query (docs/manual/reconciliation.md)")
        _check_requested_period(executions, asked)
    except (StatementRefused, FlexRejected, FlexUnavailable, OSError) as refused:
        proof.update(_set_aside(refused, token, account_id, credentials, "TI_IBKR_FLEX_TRADES_QUERY_ID"),
                     state=PROOF_SET_ASIDE)
        say("flex: executions proof set aside: " + proof["reason"])
        return proof
    proof.update(state=PROOF_READ, query="trades", section=executions.section, from_date=executions.from_date,
                 to_date=executions.to_date, fetched_at=_stamp(fetched_at),
                 covered_until=_stamp(covered_until(executions.to_date, fetched_at)),
                 executions=[{"id": i, "at": _stamp(at)} for i, at in executions.rows])
    say("flex: executions proof: {} execution(s) for {} to {}, every one listed up to {}".format(
        len(executions.rows), executions.from_date, executions.to_date, proof["covered_until"]))
    return proof


def _write_proof(ledger_path, text, say):
    """Write the executions proof text whole; on failure remove the earlier proof, so none stands for this reading,
    say why and return True (step 5 of the module). The cash and costs ledgers are written either way."""
    path = executions_path(ledger_path)
    try:
        _write_whole(path, text)
        return False
    except OSError as unwritten:
        try:
            os.unlink(path)
            left = "the earlier proof is removed, so the morning delivery finds none"
            try:
                _sync_directory(os.path.dirname(path))
            except OSError as unsynced:
                left += ", but its removal may not survive a crash ({})".format(unsynced.strerror or unsynced)
        except FileNotFoundError:
            left = "no earlier proof is left"
        except OSError as stuck:
            left = "the earlier proof could not be removed either ({}): its folder is not writable".format(
                stuck.strerror or stuck)
        say("flex: the executions proof cannot be written ({}); {}".format(unwritten.strerror or unwritten, left))
        return True


def _check_requested_period(executions, asked):
    """StatementRefused unless the statement covers the period asked for (fd, td; step 5 of the module).

    It may start at the first NYSE session on or after the day asked for and end at the last session on or before
    the day asked for, IBKR's statement having no business on the days between; anything later or earlier means IBKR
    answered with another period (the query's saved one, Today), and the proof is set aside (fail closed,
    AGENTS.md)."""
    want_from, want_to = _flex_day(asked[0]), _flex_day(asked[1])
    got_from, got_to = _flex_day(executions.from_date), _flex_day(executions.to_date)
    try:
        latest_from = want_from
        while not nyse_calendar.is_trading_day(latest_from) and latest_from < want_to:
            latest_from += timedelta(days=1)
        earliest_to = want_to
        while not nyse_calendar.is_trading_day(earliest_to) and earliest_to > want_from:
            earliest_to -= timedelta(days=1)
    except nyse_calendar.OutOfRange:
        latest_from, earliest_to = want_from, want_to
    if got_from > latest_from or got_to < earliest_to:
        raise StatementRefused("IBKR ignored the requested dates: the reader asked for {} to {}, and the Trade "
                               "Confirmation statement covers {} to {}".format(asked[0], asked[1],
                                                                              executions.from_date,
                                                                              executions.to_date))


def _unfinished_proof(checked_at, account_id):
    """The executions proof a reading begun at checked_at writes before it asks IBKR for anything (step 5 of the
    module): set aside until the reading ends."""
    return json.dumps({"state": PROOF_SET_ASIDE, "checked_at": checked_at, "account_id": account_id, "code": None,
                       "reason": "a Flex reading began at {} and has not finished (it is running, or was stopped "
                                 "part way)".format(checked_at)}, sort_keys=True) + "\n"


def _running(checked_at):
    """A status file's text for a reading begun at checked_at and not yet finished."""
    return json.dumps({"state": "running", "checked_at": checked_at}, sort_keys=True) + "\n"


def _write_running(status_path, checked_at):
    """Write "running" to status_path and return None, or return the OSError that stopped it. The caller raises it
    inside _hold_coverage_on_refusal once the ledger and its coverage are read, so a failed status write discards
    the batch like any other refusal and holds coverage back (ADR 0019, note of 2027-01-01), while "running" is
    still written before the ledger is read."""
    try:
        _write_whole(status_path, _running(checked_at))
    except OSError as failed:
        return failed
    return None


def _covered_to(statement, coverage):
    """On success, the day before the statement's toDate, never earlier than coverage's covered_to."""
    covered_to = _day_text(_flex_day(statement.to_date) - timedelta(days=1))
    if coverage is not None and coverage["covered_to"] > covered_to:
        covered_to = coverage["covered_to"]
    return covered_to


def _read_ledger_and_coverage(read_ledger, ledger_path, coverage_path, approved_at):
    """Read coverage first, then the costs or dividends ledger. Refuse the step if either read fails.
    Remove unreadable coverage. Without the ledger we cannot identify corrections, so keep coverage only
    when it requires an earlier start than removal would. This assumes the reader's own coverage file is
    intact. Validation checks only its shape (ADR 0019, "Note (2027-01-01): a discarded cost or dividend
    batch holds coverage back", clarification of 2027-01-02 on an unreadable ledger)."""
    try:
        coverage = read_coverage(coverage_path, cash=False)
    except (StatementRefused, OSError) as refused:
        _remove_coverage_and_refuse(coverage_path, str(refused), missing_ok=True)
    try:
        return read_ledger(ledger_path), coverage
    except (StatementRefused, OSError) as refused:
        if coverage is None:
            raise
        reread = _flex_day(coverage["covered_to"]) + timedelta(days=1)
        try:
            approval_day = approved_at.astimezone(NEW_YORK).date()
        except OverflowError:
            # No New York day to compare with: nothing shows the bound is
            # earlier, so it is removed as any other (fail closed, AGENTS.md).
            approval_day = None
        if approval_day is not None and reread < approval_day:
            raise StatementRefused(
                "{} (coverage kept: the next reading must reach back to {}, before the first run's approval day)"
                .format(refused, _day_text(reread))) from refused
        _remove_coverage_and_refuse(coverage_path, str(refused))


@contextmanager
def _hold_coverage_on_refusal(path, coverage, rows, ledger, approved_at, kinds):
    """Hold coverage back on any refusal that discards the batch, even a coverage gap (ADR 0019, 2027-01-01).
    A ledger that cannot be written (OSError) is such a refusal. Check malformed rows separately: they have no
    Posting, and XML order need not be posting order."""
    try:
        yield
    except (StatementRefused, OSError) as refused:
        if coverage is None:
            raise
        postings, failures = rows
        days = []
        for row, _ in failures:
            # An unknown type could belong to either ledger. A known type cannot rule out a recorded ID.
            kind = KINDS.get(row.get("type"))
            if kind is not None and kind not in kinds and ID_PREFIX + row.get("transactionID", "") not in ledger:
                continue
            try:
                moment, _ = _flex_time(row.get("dateTime"), "refused posting")
            except StatementRefused:
                _reduce_coverage(path, coverage, None, refused)
                raise
            days.append(moment.astimezone(NEW_YORK).date())
        first = next(_pending_postings(postings, ledger, approved_at, kinds, []), None)
        if first:
            days.append(first[0].as_of.astimezone(NEW_YORK).date())
        if days:
            day = min(days)
            reduced = _reduce_coverage(path, coverage, day, refused)
            if reduced is not None and isinstance(refused, _LateStart):
                raise _LateStart(refused.from_date, reduced["covered_to"], day) from refused
        raise


def _reduce_coverage(path, coverage, day, refused):
    """Return the reduced coverage or None if day is already uncovered. If the earlier bound cannot be saved,
    require a first reading again (ADR 0019, 2027-01-01). Only the coverage file is replaceable, never the ledger."""
    if day is None:
        reason = "{} (cannot establish the posting day for coverage)".format(refused)
    elif day > _flex_day(coverage["covered_to"]):
        return
    else:
        try:
            earlier = dict(coverage, covered_to=_day_text(day - timedelta(days=1)))
            _write_whole(path, json.dumps(earlier, sort_keys=True) + "\n")
            return earlier
        except (OSError, OverflowError) as err:
            reason = "{} (could not save coverage before {}: {})".format(refused, _day_text(day), err)
    _remove_coverage_and_refuse(path, reason)


def _remove_coverage_and_refuse(path, reason, *, missing_ok=False):
    """Durably remove stale coverage before refusing (docs/manual/reconciliation.md, "Coverage after a refusal").
    Only a failed initial read can leave it unknown whether the file existed. Even then, sync its directory
    so an earlier unlink survives a crash."""
    try:
        try:
            os.unlink(path)
        except FileNotFoundError:
            if not missing_ok:
                raise
        _sync_directory(os.path.dirname(os.path.abspath(path)))
    except OSError as stuck:
        raise StatementRefused("{} (could not durably remove stale coverage: {})".format(reason, stuck)) from stuck
    raise StatementRefused("{} (coverage removed: the next reading must reach back to the first run's approval day)"
                           .format(reason))


def _set_aside(refused, token, account_id, credentials="secrets file", query_setting="TI_IBKR_FLEX_QUERY_ID"):
    """The status fields of a reading set aside by refused: its state, its reason (masked) and IBKR's code.
    credentials names the file the Flex values came from, the one to fix after a rejection; query_setting names
    the line of the query that was rejected (the cash query's by default, the trades query's for the executions
    proof). Only setting names are printed, never a value."""
    reason = mask(str(refused), token, account_id)
    if isinstance(refused, FlexRejected):
        reason += "; check the token and query ID in the {} (TI_IBKR_FLEX_TOKEN, " \
                  "{}) and the token's expiry in Client Portal".format(credentials, query_setting)
    state = ("coverage-gap" if isinstance(refused, CoverageGap)
             else "ambiguous-transfer" if isinstance(refused, AmbiguousTransfer) else "set-aside")
    return {"state": state, "reason": reason, "code": getattr(refused, "code", None)}


def _read_costs_once(statement, approved_at, status, costs_file, now, say, token, account_id, rows):
    """The costs ledger's status after writing statement's new costs into costs_file: read with its own period
    (COVERAGE_SUFFIX beside it), so a costs ledger read later than the cash ledger first reaches back to the first
    run's approval day as the cash ledger's first reading did. A statement the cash reading did not get, status
    saying why, sets the costs aside with it; a costs refusal sets aside the costs alone. A cost IBKR restates is
    recorded as its restatement beside the reading's other costs, and said once as a notice (the status's
    "restated"): the reading goes on and advances the period, so a cost restated every day cannot grow the ledger
    without the period moving. A restatement that is not a cost this reader can write sets the costs aside, no cost
    written. The costs status is written as "running" when the costs step starts, after the cash ledger and before
    any cost is read, because the reporter reads the costs status on its own (internal/report, LoadCostLedgerFor;
    docs/manual/reconciliation.md, the costs status)."""
    costs_status = {"state": "read", "checked_at": status["checked_at"]}
    coverage_path = costs_file + COVERAGE_SUFFIX
    try:
        running_failed = _write_running(costs_file + STATUS_SUFFIX, status["checked_at"])
        if rows is None:
            raise StatementRefused("no statement was read for the costs: " + status.get("reason", ""))
        costs, coverage = _read_ledger_and_coverage(read_costs, costs_file, coverage_path, approved_at)
        with _hold_coverage_on_refusal(coverage_path, coverage, rows, costs, approved_at, COST_KINDS):
            if running_failed is not None:
                raise running_failed
            if statement is None:
                raise StatementRefused("no statement was read for the costs: " + status.get("reason", ""))
            _check_coverage(statement, coverage, approved_at, now().astimezone(NEW_YORK).date())
            cost_records, costs_before, restatements = new_costs(statement, costs, approved_at)
            # A restatement is written with the reading's other costs and the reading goes on: one restated every
            # reading still advances the period.
            for transaction_id in costs_before:
                say("flex: cost {} is dated before the first run's approval day, so it is not written".format(
                    transaction_id))
            if restatements or cost_records:
                _append(costs_file, costs, restatements + cost_records)
        covered_to = _covered_to(statement, coverage)
        _write_whole(coverage_path, json.dumps({"from_date": statement.from_date, "covered_to": covered_to},
                                               sort_keys=True) + "\n")
        costs_status.update(costs_written=len(cost_records), period=[statement.from_date, statement.to_date],
                            covered_to=covered_to)
        say("flex: wrote {} cost(s)".format(len(cost_records)))
        if restatements:
            costs_status["restated"] = len(restatements)
            say("flex: IBKR restated {}; recorded as restated, the latest value counts (docs/manual/reconciliation.md)"
                .format("; ".join("transaction {} ({})".format(r["payload"]["transaction_id"], r["note"])
                                  for r in restatements)))
    except (StatementRefused, OSError) as refused:
        costs_status.update(_set_aside(refused, token, account_id))
        say("flex: costs set aside: " + costs_status["reason"])
    return costs_status


def dividends_path(ledger_path):
    """The dividends file beside the cash ledger at ledger_path (DIVIDENDS_NAME; ADR 0019, amended 2026-12-12)."""
    return os.path.join(os.path.dirname(ledger_path), DIVIDENDS_NAME)


def _dividend_as_written(payload, restatement=False):
    """Whether payload holds the fields _dividend_record writes, each of the type it writes: kind dividend, a
    posting of DIVIDEND_POSTINGS, a symbol, an as-of stamp, a finite amount (non-zero unless a restatement, which
    reverses the earlier amount), a three-letter currency and a transaction ID (_own_transaction_id;
    DIVIDEND_RECORD; ADR 0019, amended 2026-12-12)."""
    return (set(payload) == set(DIVIDEND_PAYLOAD_FIELDS) and payload["kind"] == DIVIDEND
            and payload["posting"] in DIVIDEND_POSTINGS
            and isinstance(payload["symbol"], str) and bool(payload["symbol"])
            and payload["symbol"] == payload["symbol"].strip()
            and _stamp_as_written(payload["effective_at"])
            and _number(payload["cash_amount"]) and (restatement or payload["cash_amount"] != 0)
            and isinstance(payload["currency"], str) and re.fullmatch(r"[A-Z]{3}", payload["currency"]) is not None
            and _own_transaction_id(payload["transaction_id"]))


def read_dividends(path):
    """{record ID: latest record} of the dividends file at path ({} when it does not exist), each restated record
    counted as costs' are (read_costs); StatementRefused when one line is not as this reader writes it."""
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.read().split("\n")
    except FileNotFoundError:
        return {}
    except OSError as err:
        raise StatementRefused("the dividends file {} cannot be read: {}".format(path, err.strerror or err)) from None
    except UnicodeDecodeError:
        raise StatementRefused("the dividends file {} is not UTF-8 text, so not as this reader writes it; it is "
                               "never appended to until it is put back".format(path)) from None
    if lines[-1] != "":
        raise StatementRefused("the dividends file {} does not end with a whole line".format(path))
    records, restated = {}, {}
    for n, line in enumerate(lines[:-1], 1):
        record = _ledger_record(line)
        payload = record.get("payload") if isinstance(record, dict) else None
        if (not isinstance(record, dict) or set(record) - set(OPTIONAL_RECORD_FIELDS) != set(RECORD_FIELDS)
                or not _is_kind(record, DIVIDEND_RECORD)
                or not isinstance(payload, dict)
                or not _dividend_as_written(payload, ID_PREFIX + str(payload.get("transaction_id")) in records)
                or record["event_time"] != payload["effective_at"]
                or not _cost_id_as_written(record, records, restated)):
            raise StatementRefused("the dividends file {} line {} is not a dividend as this reader writes it; it is "
                                   "never appended to until it is put back".format(path, n))
        key = ID_PREFIX + payload["transaction_id"]
        if key in records:
            restated[key] = restated.get(key, 0) + 1
            record = dict(record, restatements=restated[key])
        records[key] = record
    return records


def _dividend_record(posting, restates=None):
    """The dividends-file record of posting, a dividend or its withholding tax, the amount as IBKR states it; with
    restates, the latest record of the same row, posting's restatement of it (RESTATED), as costs' are.
    StatementRefused when the record is not one this reader can write, its amount among them (_exactly_written)."""
    payload = {"kind": DIVIDEND, "posting": posting.kind, "symbol": posting.symbol,
               "effective_at": _stamp(posting.as_of), "cash_amount": float(posting.amount),
               "currency": posting.currency, "transaction_id": posting.transaction_id}
    record = {"id": ID_PREFIX + posting.transaction_id, "type": DIVIDEND_RECORD[0],
              "schema_version": DIVIDEND_RECORD[1], "event_time": payload["effective_at"], "source": SOURCE,
              "payload": payload}
    if restates is not None:
        was = restates["payload"]
        record["id"] += RESTATED + str(restates.get("restatements", 0) + 1)
        record["note"] = "{}{} {} {} {} on {}, now {} {} {} {} on {}".format(
            RESTATED_NOTE, was["posting"], was["symbol"], was["cash_amount"], was["currency"],
            was["effective_at"], payload["posting"], payload["symbol"], payload["cash_amount"],
            payload["currency"], payload["effective_at"])
    if not _exactly_written(posting.amount):
        raise AmountRefused("{} {} is stated as {} {} on symbol {!r}, which is not a dividend this reader can "
                            "write exactly as a JSON number. No dividend is written{}".format(
                                posting.kind, posting.transaction_id, posting.amount, posting.currency,
                                posting.symbol, _recorded_said(record)))
    if restates is None and posting.kind == DIVIDEND and not posting.symbol.strip():
        raise StatementRefused("dividend {} names no symbol, so the statement is not as required (its query "
                               "must export Symbol); no dividend is written".format(posting.transaction_id))
    if not _dividend_as_written(payload, restates is not None):
        raise StatementRefused("{} {} is stated as {} {} on symbol {!r}, which is not a dividend this reader can "
                               "write (a symbol, a finite amount its JSON number holds exactly, non-zero unless a "
                               "restatement, and a transaction ID not holding {!r}); nothing is written{}".format(
                                   posting.kind, posting.transaction_id, posting.amount, posting.currency,
                                   posting.symbol, RESTATED, _recorded_said(record)))
    return record


def new_dividends(statement, dividends, approved_at):
    """(records to write, restatements, unattributed): each dividend and withholding-tax row of statement not yet
    in dividends, in time order, one record per row; a row already recorded that IBKR now states differently is
    its restatement instead, never a change. A row dated before the New York day of the first run's approval is
    not written: it belongs to the account before the book was stated. A new dividend row with no symbol is
    StatementRefused whatever its amount or day, checked before the zero and pre-approval skips (ADR 0019, note of
    2027-01-01): a dividend always names its security, so the statement is not as required (the query lacks
    Symbol, docs/manual/reconciliation.md, "What you set up once") and the dividends are set aside with coverage
    held back. From the approval day on, the reader checks new rows for reserved IDs before skipping a zero or
    listing a withholding as unattributed (ADR 0019, note of 2027-01-01). It lists a new exact withholding with
    an ordinary ID and no symbol even at zero (tax withheld on broker interest names no security). The reading
    goes on without writing it, leaving any cash difference unexplained (ADR 0019, amended 2026-12-12). That
    is safe only because a query without Symbol is refused at its first dividend row, so unattributed cannot
    hide one."""
    written, restatements, unattributed = [], [], []
    pending = _pending_postings(statement.postings, dividends, approved_at, DIVIDEND_POSTINGS, unattributed)
    for posting, recorded in pending:
        if recorded is not None:
            restatements.append(_dividend_record(posting, restates=recorded))
        else:
            written.append(_dividend_record(posting))
    return written, restatements, unattributed


def _read_dividends_once(statement, approved_at, status, dividends_file, now, say, token, account_id, rows):
    """The dividends file's status after writing statement's new dividend and withholding-tax rows into
    dividends_file (ADR 0019, amended 2026-12-12): its own step, so a refusal sets aside the dividends alone and
    never stops a transfer or a cost being recorded. It keeps its own period (COVERAGE_SUFFIX beside it), checked
    as the costs ledger's is (_read_costs_once), so a dividends file first read, or read again, after rows left
    the statement's window is refused as a coverage gap, never read with a hole. Each record's symbol is said, so
    a dividend on a symbol the account does not hold is named, never dropped (the reader cannot see the book)."""
    dividends_status = {"state": "read", "checked_at": status["checked_at"]}
    coverage_path = dividends_file + COVERAGE_SUFFIX
    try:
        running_failed = _write_running(dividends_file + STATUS_SUFFIX, status["checked_at"])
        if rows is None:
            raise StatementRefused("no statement was read for the dividends: " + status.get("reason", ""))
        dividends, coverage = _read_ledger_and_coverage(read_dividends, dividends_file, coverage_path, approved_at)
        with _hold_coverage_on_refusal(coverage_path, coverage, rows, dividends, approved_at, DIVIDEND_POSTINGS):
            if running_failed is not None:
                raise running_failed
            if statement is None:
                raise StatementRefused("no statement was read for the dividends: " + status.get("reason", ""))
            _check_coverage(statement, coverage, approved_at, now().astimezone(NEW_YORK).date())
            records, restatements, unattributed = new_dividends(statement, dividends, approved_at)
            if records or restatements:
                _append(dividends_file, dividends, restatements + records)
        covered_to = _covered_to(statement, coverage)
        _write_whole(coverage_path, json.dumps({"from_date": statement.from_date, "covered_to": covered_to},
                                               sort_keys=True) + "\n")
        if unattributed:
            dividends_status["unattributed"] = unattributed
            say("flex: withholding {} names no symbol, so it is not written; its cash is left an "
                "unexplained difference (docs/manual/reconciliation.md)".format(", ".join(unattributed)))
        for record in records:
            payload = record["payload"]
            say("flex: {} {} on {}: {} {} recorded in the dividends file".format(
                payload["posting"], payload["transaction_id"], payload["symbol"], payload["cash_amount"],
                payload["currency"]))
        if restatements:
            dividends_status["restated"] = len(restatements)
            say("flex: IBKR restated {}; recorded as restated, the latest value counts (ADR 0019, amended "
                "2026-12-12)".format(", ".join(r["payload"]["transaction_id"] for r in restatements)))
        dividends_status.update(dividends_written=len(records),
                                symbols=sorted({r["payload"]["symbol"] for r in records}),
                                period=[statement.from_date, statement.to_date], covered_to=covered_to)
    except (StatementRefused, OSError) as refused:
        dividends_status.update(_set_aside(refused, token, account_id))
        say("flex: dividends set aside: " + dividends_status["reason"])
    return dividends_status


def _append(costs_file, costs, records):
    """records added to the end of the costs ledger costs_file, whose records costs are, whole or not at all."""
    kept = ""
    if costs:
        with open(costs_file, encoding="utf-8") as f:
            kept = f.read()
    _write_whole(costs_file, kept + "".join(_line(r) for r in records))


def read_key(path, key, strict=False):
    """The bare value of key's one line, or StatementRefused without echoing a value.

    Strict account-local Flex values retain whitespace for refusal per docs/manual/reconciliation.md,
    "What you set up once"; other callers keep the existing surrounding-whitespace tolerance.
    """
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.read().splitlines()
    except OSError as err:
        raise StatementRefused("cannot read the secrets file {}: {}".format(path, err.strerror or err)) from None
    found = [line.split("=", 1)[1] for line in lines if "=" in line and line.split("=", 1)[0] == key]
    if not strict:
        found = [value.strip() for value in found]
    if len(found) != 1 or not found[0]:
        raise StatementRefused("the secrets file {} does not hold exactly one filled-in {} line".format(path, key))
    if re.search(r"[\s\"']", found[0]):
        raise StatementRefused("the {} line of {} is not KEY=VALUE with a bare value: no quotes, no spaces".format(
            key, path))
    return found[0]


def read_optional_key(path, key):
    """key's bare value in the KEY=VALUE file at path, or None when it has no such line or the line is empty;
    StatementRefused for two lines or a value that is not bare, never echoing a value."""
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.read().splitlines()
    except OSError as err:
        raise StatementRefused("cannot read the secrets file {}: {}".format(path, err.strerror or err)) from None
    found = [line for line in lines if "=" in line and line.split("=", 1)[0] == key]
    if not found or (len(found) == 1 and not found[0].split("=", 1)[1].strip()):
        return None
    return read_key(path, key)


FLEX_KEYS = ("TI_IBKR_FLEX_TOKEN", "TI_IBKR_FLEX_QUERY_ID", "TI_IBKR_FLEX_TRADES_QUERY_ID")


def read_flex_credentials(account_path, secrets_path, instance="boost"):
    """Select one file's Flex values per docs/manual/reconciliation.md, "What you set up once".

    Account-local Flex lines never borrow a token or query from the shared file; values never enter diagnostics.
    Any line naming TI_IBKR_FLEX that is not exactly a known KEY=VALUE is refused, so a typo, an indent or an
    export prefix never drops a value or falls back. An IRA's paper account has its own IBKR login, so an IRA
    reads only its account file: secrets.env's Flex values are Boost's login's.
    """
    try:
        with open(account_path, encoding="utf-8") as f:
            lines = [line for line in f.read().splitlines()
                     if "TI_IBKR_FLEX" in line and not line.lstrip().startswith("#")]
    except OSError as err:
        raise StatementRefused("cannot read the account file {}: {}".format(
            account_path, err.strerror or err)) from None
    for line in lines:
        if "=" not in line or line.split("=", 1)[0] not in FLEX_KEYS:
            raise StatementRefused("the account file {} has a TI_IBKR_FLEX line that is not exactly KEY=VALUE "
                                   "with one of {} as the key (no indent, no export, no space)".format(
                                       account_path, ", ".join(FLEX_KEYS)))
    keys = {line.split("=", 1)[0] for line in lines}
    if not keys and instance != "boost":
        raise StatementRefused("the account file {} holds no TI_IBKR_FLEX_TOKEN line: this account's Flex token "
                               "and queries come from its own IBKR login, never from the secrets file".format(
                                   account_path))
    if keys:
        token = read_key(account_path, "TI_IBKR_FLEX_TOKEN", strict=True)
        query_id = read_key(account_path, "TI_IBKR_FLEX_QUERY_ID", strict=True)
        trades = (read_key(account_path, "TI_IBKR_FLEX_TRADES_QUERY_ID", strict=True)
                  if "TI_IBKR_FLEX_TRADES_QUERY_ID" in keys else None)
        return token, query_id, trades, "account file"
    return (read_key(secrets_path, "TI_IBKR_FLEX_TOKEN"),
            read_key(secrets_path, "TI_IBKR_FLEX_QUERY_ID"),
            read_optional_key(secrets_path, "TI_IBKR_FLEX_TRADES_QUERY_ID"), "secrets file")


INSTANCES = ("boost", "trad-ira", "roth-ira")


def account_key(instance):
    """The KEY of instance's IBKR account line: IBKR_ACCOUNT_BOOST, IBKR_ACCOUNT_TRAD_IRA, IBKR_ACCOUNT_ROTH_IRA."""
    return "IBKR_ACCOUNT_" + instance.upper().replace("-", "_")


RESOLUTION = re.compile(r"([^\s=]+)=(.*)")


def _resolutions(texts):
    """{transaction ID: decision} of `--resolve ID=DECISION` texts; StatementRefused for one not so."""
    decisions = {}
    for text in texts:
        match = RESOLUTION.fullmatch(text)
        if not match or match.group(2) not in DECISIONS:
            raise StatementRefused("--resolve {!r} is not TRANSACTION_ID={} or TRANSACTION_ID={}".format(
                text, IN_FIRST_BOOK, AFTER_APPROVAL))
        if decisions.get(match.group(1), match.group(2)) != match.group(2):
            raise StatementRefused("--resolve names transfer {} twice, with both decisions".format(match.group(1)))
        decisions[match.group(1)] = match.group(2)
    return decisions


def command(args, err, get=_get, sleep=time.sleep, now=lambda: datetime.now(timezone.utc)):
    """`flex`'s exit status: 0 for a reading or a recorded decision, 1 for a refusal or a set-aside (why on err).

    With --resolve, the owner's decisions are recorded beside the ledger and nothing is read: the next reading
    honours them."""
    if args.resolve:
        try:
            decisions = _resolutions(args.resolve)
            record_resolutions(args.ledger, decisions)
        except (StatementRefused, OSError) as refusal:
            print("refused: {}".format(mask(str(refusal))), file=err)
            return 1
        for transaction_id, decision in sorted(decisions.items()):
            print("flex: transfer {} recorded as {}; the next reading honours it".format(transaction_id, decision),
                  file=err)
        return 0
    missing = [flag for flag, value in (("--secrets", args.secrets), ("--account-secrets", args.account_secrets),
                                        ("--instance", args.instance), ("--engine-log", args.engine_log))
               if value is None]
    if missing:
        print("refused: a reading needs {}".format(", ".join(missing)), file=err)
        return 1
    try:
        token, query_id, trades_query_id, source = read_flex_credentials(args.account_secrets, args.secrets,
                                                                          args.instance)
        account_id = read_key(args.account_secrets, account_key(args.instance))
    except StatementRefused as refusal:
        print("refused: {}".format(mask(str(refusal))), file=err)
        return 1
    print("flex: Flex values from the {}".format(source), file=err)
    return 0 if read_once(token, query_id, account_id, args.engine_log, args.ledger, get=get, sleep=sleep,
                          now=now, err=err, trades_query_id=trades_query_id, credentials=source,
                          dividends=args.dividends) else 1
