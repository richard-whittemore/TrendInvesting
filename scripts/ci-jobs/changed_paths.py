"""Select the light CI set only for a complete docs-only PR diff (docs/development.md, "What CI runs")."""
import os
import re
import subprocess


def documentation(path):
    name = path.rsplit(b"/", 1)[-1]
    if (not name or name.endswith((b".go", b".py", b".sh")) or name in (b"Makefile", b"go.mod")
            or path.startswith(b".github/workflows/")):
        return False
    return path.startswith(b"docs/") or name.endswith(b".md") or name.startswith(b"README")


def docs_only(event, base, head):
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
