"""Check the report on stdin for exactly one verdict, a complete final PASS
(docs/manual/shadow-replay.md, "In the release and nightly on main").
The caller also checks the process exit status.
"""

import re
import sys

# WriteReport in internal/shadow/report.go emits two PASS forms, each with
# an optional older-rules note. Match bytes so no trailing data is lost.
PASS = re.compile(
    rb"PASS: every decision of [1-9][0-9]* session\(s\) in [1-9][0-9]* log\(s\) matched production's"
    rb"(?: exactly|, but for [1-9][0-9]* declared difference\(s\) shown above)"
    rb"(?:; [1-9][0-9]* log\(s\) recorded under older rules are reported above)?\n?"
)
# Every line that begins with PASS or FAIL, after any leading spaces, counts
# as a verdict, well formed or not, so a malformed earlier verdict cannot
# hide behind a complete last line (fail closed, AGENTS.md rule 5).
VERDICT = re.compile(rb"\s*(?:PASS|FAIL)")


def passed(report):
    last = b""
    verdicts = 0
    for line in report:
        if VERDICT.match(line):
            verdicts += 1
        last = line
    return verdicts == 1 and PASS.fullmatch(last) is not None


if __name__ == "__main__":
    sys.exit(0 if passed(sys.stdin.buffer) else 1)
