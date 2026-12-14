"""Account numbers masked out of text the adapter prints or logs.

A stop message or a log line is pasted into tickets and chats, and the
repository is public: no account number leaves the machine that way.

Rule: ADR 0028 (the account numbers are secrets). Callers pass the configured
account_id, so that number is masked even where it does not match the pattern.

The Go twin is internal/accountid (accountid.go), which the replay's report and the alerts mask by. The two patterns
are written separately; the tests of both read one shared table, internal/accountid/accountidtest/accounts.json, so a
row they treat differently fails one side (lessons-2026-10.md L12).
"""
import re

# A run of ASCII letters and digits: only those make a longer word, so a number between underscores or punctuation
# is still a number.
_TOKEN = re.compile(r"[A-Za-z0-9]+")

# A whole token that is an IBKR account number, as internal/accountid reads it: one or two capitals and five to nine
# digits (U1234567, DU1234567); a paper (DU) or paper advisor (DF) account with five or more capitals and digits after
# the prefix (DUX1234567); and U or DU with four or more digits. The lookahead asks for a digit somewhere in the
# token: every IBKR account number has digits, and a word of capitals alone (DURATION, DUPLICATE) is not one.
# Private: it matches a whole token only (use fullmatch); searching inside longer text would match within a word.
_ACCOUNT_NUMBER = re.compile(r"(?=[0-9A-Z]*[0-9])(?:[A-Z]{1,2}[0-9]{5,9}|D[UF][0-9A-Z]{5,}|D?U[0-9]{4,})")


def mask_account_numbers(text, replacement="<account>"):
    """text with every token shaped like an IBKR account number replaced by replacement."""
    return _TOKEN.sub(lambda m: replacement if _ACCOUNT_NUMBER.fullmatch(m.group()) else m.group(), text)


def mask_accounts(text, account_id):
    """text with the configured account and anything shaped like an IBKR account number replaced by <account>.

    Rule: ADR 0028 (the account numbers are secrets). Callers must pass the configured account_id.
    """
    if account_id:
        text = text.replace(account_id, "<account>")
    return mask_account_numbers(text)
