"""Select light checks plus deploy only for a complete docs-only PR diff (docs/development.md, "What CI runs")."""
import os
import re
import subprocess


# Keep every go:embed package inside these excluded trees, so even a new
# file matched by a directory or glob runs full CI (docs/development.md, "What CI runs").
PROGRAM_TREES = (b"cmd/", b"internal/", b"adapter/")
# Recorded declarations resolve headings in these files during engine tests
# (docs/manual/shadow-replay.md, "Declaring an expected difference").
SHADOW_REFERENCES = {b"docs/manual/engine.md", b"docs/manual/momentum.md"}


def documentation(path):
    """Count only known prose and images after excluding program and test inputs (docs/development.md, "What CI runs")."""
    name = path.rsplit(b"/", 1)[-1]
    if (path.startswith(PROGRAM_TREES) or path.startswith(b".github/workflows/")
            or b"testdata" in path.split(b"/") or path in SHADOW_REFERENCES):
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
        diff = subprocess.run(["git", "diff", "--no-renames", "--name-only", "-z", f"{base}...{head}", "--"],
                              capture_output=True, check=True, timeout=30)
    except (OSError, subprocess.SubprocessError):
        return False
    # Git can warn about multiple merge bases and still return success.
    if diff.stderr or not diff.stdout.endswith(b"\0"):
        return False
    return all(documentation(path) for path in diff.stdout[:-1].split(b"\0"))


if __name__ == "__main__":
    result = docs_only(os.getenv("GITHUB_EVENT_NAME"), os.getenv("BASE_SHA", ""), os.getenv("HEAD_SHA", ""))
    print("docs_only=true" if result else "docs_only=false")
