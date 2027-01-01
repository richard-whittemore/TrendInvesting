"""Select light checks plus deploy only for a complete docs-only PR diff (docs/development.md, "What CI runs")."""
import os
import re
import subprocess


# Keep every go:embed package inside these excluded trees, so even a new
# file matched by a directory or glob runs full CI (docs/development.md, "What CI runs").
PROGRAM_TREES = (b"cmd/", b"internal/", b"adapter/")
# Cover shadow declarations and standalone docs paths in the engine and
# its tests (docs/development.md, "What CI runs").
SHADOW_REFERENCES = {
    b"docs/manual/engine.md", b"docs/manual/momentum.md", b"docs/manual/shadow-replay.md",
    b"docs/runbooks/durable-log.md", b"docs/runbooks/first-dry-run-day.md", b"docs/runbooks/first-paper-order.md",
}
# Engine tests read every matching template, and adapter tests run commands from
# the manual chapter (docs/development.md, "What CI runs").
TEMPLATE_TREE = b"deploy/etc/engines/"
EXECUTED_CHAPTER = b"docs/manual/ibkr-adapter.md"
IMAGE_SUFFIXES = (b".png", b".jpg", b".svg")
ABSENT = b"0" * 40


def documentation(path):
    """Count only known prose and images after excluding program and test inputs (docs/development.md, "What CI runs")."""
    parts = path.split(b"/")
    root, name = parts[0], parts[-1]
    if (path.startswith(PROGRAM_TREES + (TEMPLATE_TREE, b".github/workflows/"))
            or b"testdata" in parts or path in SHADOW_REFERENCES or path == EXECUTED_CHAPTER):
        return False
    # A tracked directory can block a skipped job's output (docs/development.md, "What CI runs").
    if (root in (b"arm64-manifests", b"coverage.out", b"coverage.txt")
            or (root.startswith(b"engine-") and root.endswith((b".json", b".out")))):
        return False
    under_docs = path.startswith(b"docs/")
    if name.startswith(b"README"):
        return name == b"README.md" or (name == b"README" and not under_docs)
    return name.endswith(b".md") or (under_docs and name.endswith(IMAGE_SUFFIXES))


def git_output(*args):
    """Reject even successful commands with warnings such as multiple merge bases (docs/development.md, "What CI runs")."""
    try:
        run = subprocess.run(["git", *args], capture_output=True, check=True, timeout=30)
    except (OSError, subprocess.SubprocessError):
        return None
    return None if run.stderr else run.stdout


def text_blob(oid):
    """Prose must be readable UTF-8 without NUL (docs/development.md, "What CI runs")."""
    blob = git_output("cat-file", "blob", oid.decode("ascii"))
    if blob is None or b"\0" in blob:
        return False
    try:
        blob.decode("utf-8")
    except UnicodeDecodeError:
        return False
    return True


def documentation_diff(*revisions):
    """Check both sides of every change, including both names of a move (docs/development.md, "What CI runs")."""
    diff = git_output("diff", "--no-renames", "--raw", "--no-abbrev", "-z", *revisions, "--")
    if not diff or not diff.endswith(b"\0"):
        return False
    fields = diff[:-1].split(b"\0")
    if len(fields) % 2:
        return False
    modes = {b"A": (b"000000", b"100644"), b"D": (b"100644", b"000000"), b"M": (b"100644", b"100644")}
    for i in range(0, len(fields), 2):
        path = fields[i + 1]
        header = re.fullmatch(rb":([0-7]{6}) ([0-7]{6}) ([0-9a-f]{40}) ([0-9a-f]{40}) ([ADM])", fields[i])
        if not header or not documentation(path):
            return False
        old, new, before, after, status = header.groups()
        if (old, new) != modes[status]:
            return False
        if (before == ABSENT) != (status == b"A") or (after == ABSENT) != (status == b"D"):
            return False
        if not path.endswith(IMAGE_SUFFIXES) and not all(
                text_blob(oid) for oid in (before, after) if oid != ABSENT):
            return False
    return True


def docs_only(event, base, head, merge):
    """Require the PR and its verified merge checkout to qualify (docs/development.md, "What CI runs")."""
    if event != "pull_request" or not all(re.fullmatch("[0-9a-f]{40}", sha) for sha in (base, head, merge)):
        return False
    if git_output("rev-list", "-1", "--parents", "HEAD") != f"{merge} {base} {head}\n".encode("ascii"):
        return False
    return documentation_diff(f"{base}...{head}") and documentation_diff(base, merge)


if __name__ == "__main__":
    result = docs_only(os.getenv("GITHUB_EVENT_NAME"), os.getenv("BASE_SHA", ""),
                       os.getenv("HEAD_SHA", ""), os.getenv("GITHUB_SHA", ""))
    print("docs_only=true" if result else "docs_only=false")
