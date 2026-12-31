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
    if under_docs:
        return name.endswith((b".md", b".png", b".jpg", b".svg"))
    return name.endswith(b".md")


def docs_only(event, base, head):
    """Allow a skip only for a complete, unambiguous, nonempty docs-only PR diff (docs/development.md, "What CI runs")."""
    if event != "pull_request" or not all(re.fullmatch("[0-9a-f]{40}", sha) for sha in (base, head)):
        return False
    # Compare the event's commits from their merge base. Disabling rename detection
    # lists both names, so a move into docs cannot hide a deletion elsewhere.
    try:
        diff = subprocess.run(["git", "diff", "--no-renames", "--raw", "--no-abbrev", "-z", f"{base}...{head}", "--"],
                              capture_output=True, check=True, timeout=30)
    except (OSError, subprocess.SubprocessError):
        return False
    # Git can warn about multiple merge bases and still return success.
    if diff.stderr or not diff.stdout.endswith(b"\0"):
        return False
    fields = diff.stdout[:-1].split(b"\0")
    if len(fields) % 2:
        return False
    modes = {b"A": (b"000000", b"100644"), b"D": (b"100644", b"000000"), b"M": (b"100644", b"100644")}
    for i in range(0, len(fields), 2):
        header = re.fullmatch(rb":([0-7]{6}) ([0-7]{6}) ([0-9a-f]{40}) ([0-9a-f]{40}) ([ADM])", fields[i])
        if not header or not documentation(fields[i + 1]):
            return False
        old, new, before, after, status = header.groups()
        if (old, new) != modes[status]:
            return False
        if (before == b"0" * 40) != (status == b"A") or (after == b"0" * 40) != (status == b"D"):
            return False
    return True


if __name__ == "__main__":
    result = docs_only(os.getenv("GITHUB_EVENT_NAME"), os.getenv("BASE_SHA", ""), os.getenv("HEAD_SHA", ""))
    print("docs_only=true" if result else "docs_only=false")
