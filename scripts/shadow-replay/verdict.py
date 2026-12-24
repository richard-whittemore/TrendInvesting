"""Check the report on stdin for exactly one verdict, a complete final PASS
(docs/manual/shadow-replay.md, "In the release and nightly on main").
The caller also checks the process exit status. With --none, check instead
that the text on stdin, the engine's standard error, holds no verdict line.
Text that holds anything but printable ASCII (space to tilde), tabs and
U+2026, with which the engine marks a shortened value or a masked account
(the newline that ends a line aside), fails either check, so any other
non-ASCII character, such as in a declaration's reason or path, fails the
replay.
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


# Printable ASCII, tabs and U+2026 (its UTF-8 bytes; visible and no letter, so
# it cannot hide or imitate a verdict word), with only the newline that ends
# the line. Anything else (a carriage return, a terminal code, a character that shows as blank or
# looks like a letter of PASS or FAIL) can make the reader see a verdict the
# checks below do not count, so the whole text is refused (fail closed,
# AGENTS.md rule 5).
READABLE = re.compile(rb"(?:[\t -~]|\xe2\x80\xa6)*\n?")
# Every line where PASS or FAIL comes before any letter counts as a verdict,
# well formed or not, so a malformed earlier verdict cannot hide behind a
# complete last line.
VERDICT = re.compile(rb"[^A-Za-z]*(?:PASS|FAIL)")


def verdict_lines(report):
    """Return the verdict line count and the last line, or None for text
    that is refused as unreadable."""
    last = b""
    verdicts = 0
    for line in report:
        if READABLE.fullmatch(line) is None:
            return None
        if VERDICT.match(line):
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
