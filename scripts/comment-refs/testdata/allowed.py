#!/usr/bin/env python3
"""A module docstring that cites ADR 0025 and docs/manual/server.md."""

import re  # noqa: F401

COLOUR = "#fff"  # a hex colour such as #c4001a is not a ticket
TICKET_LIKE = "want #100 and PR #3"  # the string above is data, not a comment
PATTERN = re.compile(r"#\d+")  # matches a hash and digits (type: ignore)


def f():
    """Return a string with a hash: see ADR 0029."""
    s = "issue 12 # not a comment"
    return s  # noqa


# The rule is ADR 0026's; the lesson is in docs/development.md.
# pylint: disable=invalid-name
