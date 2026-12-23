"""Check the report on stdin for exactly one verdict, a complete final PASS
(docs/manual/shadow-replay.md, "In the release and nightly on main").
The caller also checks the process exit status. With --none, check instead
that the text on stdin, the engine's standard error, holds no verdict line.
Text that is not UTF-8, or that holds any character that is neither
printable nor a space or tab (the newline that ends a line aside), fails
either check.
"""

import re
import sys

# WriteReport in internal/shadow/report.go emits two PASS forms, each with
# an optional older-rules note. Match bytes so no trailing data is lost.
COUNT = rb"([1-9][0-9]{0,18})"
PASS = re.compile(
    rb"PASS: every decision of " + COUNT + rb" session\(s\) in " + COUNT + rb" log\(s\) matched production's"
    rb"(?: exactly|, but for " + COUNT + rb" declared difference\(s\) shown above)"
    rb"(?:; " + COUNT + rb" log\(s\) recorded under older rules are reported above)?\n?"
)
# The engine prints each count with %d from a Go int, 64 bits on the server.
MAX_COUNT = 2**63 - 1


def is_verdict(text):
    """Every line where PASS or FAIL comes before any ASCII letter counts as
    a verdict, well formed or not, so a malformed earlier verdict cannot hide
    behind a complete last line. Whatever precedes it is skipped, since a
    code point Python calls printable can still render blank or as nothing
    (fail closed, AGENTS.md rule 5)."""
    return re.match(r"[^A-Za-z]*(?:PASS|FAIL)", text) is not None


def is_readable(text):
    """A character Python does not call printable (a carriage return, a
    Unicode line separator, a byte-order mark, an escape) can make a verdict
    after it look like a line of its own, so the whole text is refused (fail
    closed, AGENTS.md rule 5). Only a tab and the newline that ends the line
    are allowed."""
    return all(c == "\t" or c.isprintable() for c in text.removesuffix("\n"))


def verdict_lines(report):
    """Return the verdict line count and the last line, or None for text
    that is refused: not UTF-8, or not readable."""
    last = b""
    verdicts = 0
    for line in report:
        try:
            text = line.decode("utf-8")
        except UnicodeDecodeError:
            return None
        if not is_readable(text):
            return None
        if is_verdict(text):
            verdicts += 1
        last = line
    return verdicts, last


def passed(report):
    lines = verdict_lines(report)
    if lines is None:
        return False
    verdicts, last = lines
    match = PASS.fullmatch(last)
    if verdicts != 1 or match is None:
        return False
    return all(int(n) <= MAX_COUNT for n in match.groups() if n is not None)


def no_verdict(text):
    lines = verdict_lines(text)
    return lines is not None and lines[0] == 0


if __name__ == "__main__":
    if sys.argv[1:] == ["--none"]:
        sys.exit(0 if no_verdict(sys.stdin.buffer) else 1)
    if sys.argv[1:]:
        sys.exit("usage: verdict.py [--none] <text")
    sys.exit(0 if passed(sys.stdin.buffer) else 1)
