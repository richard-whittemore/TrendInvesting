#!/usr/bin/env python3
"""Refuse source comments that cite a ticket, a pull request or a code review.

The mechanical half of docs/development.md's "Source comment standard": a
comment cites a rule, an ADR, a lesson or the manual, never a ticket number,
a PR number or a code review, because those go stale the day the ticket
closes and are reachable from git blame anyway.

Go comments are found with a small lexer that skips string, raw-string and
rune literals; Python comments with the tokenize module, and docstrings with
ast; shell, Makefile, Dockerfile, workflow and systemd comments are whole
lines whose first non-blank character is "#" (a trailing "#" after code may
sit inside a quoted string, so it is not read). docs/ and Markdown are out
of scope, and so is research/history/, kept as evidence (AGENTS.md rule 6).

With no arguments it checks every tracked file in scope under the current
repository; with paths it checks those files. It exits 1 on any finding.
"""

import ast
import io
import os
import re
import subprocess
import sys
import tokenize
from typing import NamedTuple

PATTERNS = [
    # A "#" and up to five digits that stand as a word of their own, bare or
    # in parentheses. Not a hex colour ("#1a2b3c"), an HTML entity ("&#39;"),
    # a URL fragment ("page#12") or "C#7".
    re.compile(r"(?<![\w&#/])#\d{1,5}(?!\w)"),
    re.compile(r"\bPRs?\s*#?\d+"),
    re.compile(r"\bpull requests?\s*#?\d+", re.IGNORECASE),
    re.compile(r"\b(?:issue|ticket)s?\s*#?\d+", re.IGNORECASE),
    re.compile(r"\breview[- ]rounds?\b", re.IGNORECASE),
    re.compile(r"\bper review\b", re.IGNORECASE),
    re.compile(r"\bthis branch\b", re.IGNORECASE),
    re.compile(r"github\.com/[^/\s]+/[^/\s]+/(?:issues|pull)/\d+"),
    # GitHub's short forms: an owner and repository joined to a number by a
    # hash, and "GH-" with a number. The owner must start a word, so a URL
    # fragment is not read as one.
    re.compile(r"(?<![\w./:-])[\w.-]+/[\w.-]+#\d+\b"),
    re.compile(r"\bGH-\d+\b"),
]

OUT_OF_SCOPE_PREFIXES = (
    "docs/",
    "research/history/",
    "scripts/comment-refs/testdata/",
    "vendor/",
)

SHELL_SUFFIXES = (".sh", ".yml", ".yaml", ".service", ".timer", ".toml",
                  ".env", ".conf")
SHELL_NAMES = ("Makefile", "Dockerfile")


class Finding(NamedTuple):
    path: str
    line: int
    text: str
    match: str


def spans(text):
    """Return the (start, end) of every reference in text, overlaps merged."""
    raw = sorted(m.span() for pattern in PATTERNS for m in pattern.finditer(text))
    merged = []
    for start, end in raw:
        if merged and start < merged[-1][1]:
            merged[-1] = (merged[-1][0], max(end, merged[-1][1]))
        else:
            merged.append((start, end))
    return merged


def references(text):
    """Return every ticket, PR or code-review reference in comment text."""
    return [text[start:end] for start, end in spans(text)]


def blocks(lines):
    """Group (line, text) pairs on consecutive lines into one comment block,
    so a reference broken across two comment lines is still read whole."""
    block = []
    for number, text in lines:
        if block and number != block[-1][0] + 1:
            yield block
            block = []
        block.append((number, text))
    if block:
        yield block


def language(path):
    """Return the comment syntax a file is read with, or None if unread."""
    name = os.path.basename(path)
    if path.endswith(".go"):
        return "go"
    if path.endswith(".py"):
        return "python"
    if name in SHELL_NAMES or path.endswith(SHELL_SUFFIXES):
        return "shell"
    return None


def in_scope(path):
    """Whether the repository scan reads this repository-relative path."""
    if path.startswith(OUT_OF_SCOPE_PREFIXES) or path.endswith(".md"):
        return False
    return language(path) is not None


def go_comments(source):
    """Yield (line, text) for each line of each Go comment."""
    i, line, n = 0, 1, len(source)
    while i < n:
        c = source[i]
        if c == "\n":
            line += 1
            i += 1
        elif source.startswith("//", i):
            end = source.find("\n", i)
            end = n if end < 0 else end
            yield line, source[i + 2:end]
            i = end
        elif source.startswith("/*", i):
            end = source.find("*/", i + 2)
            end = n if end < 0 else end
            for offset, text in enumerate(source[i + 2:end].split("\n")):
                yield line + offset, text
            line += source.count("\n", i, end)
            i = end + 2
        elif c == "`":
            end = source.find("`", i + 1)
            end = n if end < 0 else end
            line += source.count("\n", i, end)
            i = end + 1
        elif c in "\"'":
            i += 1
            while i < n and source[i] != c and source[i] != "\n":
                i += 2 if source[i] == "\\" else 1
            i += 1 if i < n and source[i] == c else 0
        else:
            i += 1


def python_comments(source):
    """Yield (line, text) for each Python comment and docstring line."""
    for tok in tokenize.generate_tokens(io.StringIO(source).readline):
        if tok.type == tokenize.COMMENT and not (
                tok.start[0] == 1 and tok.string.startswith("#!")):
            yield tok.start[0], tok.string.lstrip("#")
    lines = source.splitlines()
    for node in ast.walk(ast.parse(source)):
        if not isinstance(node, (ast.Module, ast.ClassDef, ast.FunctionDef,
                                 ast.AsyncFunctionDef)):
            continue
        body = node.body
        if (body and isinstance(body[0], ast.Expr)
                and isinstance(body[0].value, ast.Constant)
                and isinstance(body[0].value.value, str)):
            doc = body[0].value
            for number in range(doc.lineno, doc.end_lineno + 1):
                yield number, lines[number - 1]


def shell_comments(source):
    """Yield (line, text) for each whole-line "#" comment but a shebang."""
    for number, text in enumerate(source.splitlines(), 1):
        stripped = text.lstrip()
        if not stripped.startswith("#"):
            continue
        if number == 1 and stripped.startswith("#!"):
            continue
        yield number, stripped.lstrip("#")


READERS = {"go": go_comments, "python": python_comments, "shell": shell_comments}


def check_file(path):
    """Return the findings in one file, read by its language."""
    lang = language(path)
    if lang is None:
        return []
    with open(path, encoding="utf-8") as f:
        source = f.read()
    findings = []
    for block in blocks(READERS[lang](source)):
        joined = "\n".join(text for _, text in block)
        for start, end in spans(joined):
            number, text = block[joined.count("\n", 0, start)]
            match = " ".join(joined[start:end].split())
            findings.append(Finding(path, number, text.strip(), match))
    return findings


def tracked_paths(root):
    """Return the repository-relative paths git tracks under root."""
    out = subprocess.run(["git", "ls-files", "-z"], cwd=root,
                         capture_output=True, check=True).stdout
    return [p for p in out.decode("utf-8").split("\0") if p]


def main(argv):
    if argv:
        paths = argv
    else:
        root = subprocess.run(["git", "rev-parse", "--show-toplevel"],
                              capture_output=True, text=True,
                              check=True).stdout.strip()
        paths = [os.path.relpath(os.path.join(root, p))
                 for p in tracked_paths(root) if in_scope(p)
                 and os.path.exists(os.path.join(root, p))]
    findings = []
    for path in paths:
        if language(path) is None:
            print(f"{path}: not a file type the checker reads "
                  "(Go, Python, or # comments in shell, Makefile, Dockerfile, "
                  "YAML, systemd, TOML, .env or .conf)")
            return 2
        try:
            findings.extend(check_file(path))
        except (OSError, UnicodeDecodeError, SyntaxError,
                tokenize.TokenError) as err:
            print(f"{path}: cannot be read: {' '.join(str(err).split())}")
            return 1
    for f in findings:
        print(f"{f.path}:{f.line}: {f.match!r} in comment: {f.text}")
    if findings:
        print(f"{len(findings)} comment(s) cite a ticket, PR or review round; "
              "cite the rule, ADR, lesson or manual instead "
              "(docs/development.md, \"Source comment standard\").")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
