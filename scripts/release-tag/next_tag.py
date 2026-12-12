#!/usr/bin/env python3
"""Decide whether a merge to main gets a release tag, and which.

A merge is tagged when it changed go.mod, go.sum or any file directly in a
Go package that a release program is built from (its own package or one it
imports), other than a _test.go file (docs/manual/server.md, "Tagging a
release"). The programs are ti-release's one list, read with
`deploy/release.sh --programs`, the same list the release workflow builds,
so the two cannot drift. The next tag is the patch after the highest
vMAJOR.MINOR.PATCH tag, v0.1.0 if there is none. Tags not in exactly that
form (no leading zeros, no suffix) are ignored when finding the highest. A
commit that already carries such a tag gets no second one.

Prints the tag to create, or nothing. Fails closed (AGENTS.md rule 5): a
change list, tag list or package list that cannot be read is an error, never
"no change".

  next_tag.py BEFORE AFTER     run from the repository root
"""

import os
import re
import subprocess
import sys

SEMVER = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
BUILD_FILES = {"go.mod", "go.sum"}


def parse(tag):
    m = SEMVER.fullmatch(tag)
    return tuple(int(x) for x in m.groups()) if m else None


def touches_build(path, package_dirs):
    if path in BUILD_FILES:
        return True
    if path.endswith("_test.go"):
        return False
    return os.path.dirname(path) in package_dirs


def decide(changed, tags, head_tags, package_dirs):
    """The tag to create for a merge, or None."""
    if any(parse(t) for t in head_tags):
        return None
    if not any(touches_build(p, package_dirs) for p in changed):
        return None
    versions = [v for v in map(parse, tags) if v]
    if not versions:
        return "v0.1.0"
    major, minor, patch = max(versions)
    return f"v{major}.{minor}.{patch + 1}"


def cmd_dirs(listing):
    """The ./cmd packages of the programs `release.sh --programs` lists: a
    program is built from cmd/<its name without ti->
    (deploy/build-engine.sh)."""
    names = [line.split()[0] for line in listing.splitlines() if line.strip()]
    if not names:
        raise ValueError("the release program list is empty")
    return ["./cmd/" + n.removeprefix("ti-") for n in names]


def program_dirs(listing, root):
    """Repository-relative directories of `go list -deps` output, dropping
    packages outside the repository (the standard library, modules)."""
    root = root.rstrip("/")
    dirs = set()
    for line in listing.splitlines():
        d = line.strip()
        if d == root:
            dirs.add("")
        elif d.startswith(root + "/"):
            dirs.add(d[len(root) + 1:])
    return dirs


def git(*args):
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout


def main(argv):
    if len(argv) != 3 or not all(re.fullmatch(r"[0-9a-f]{40}", a) for a in argv[1:]):
        sys.exit("usage: next_tag.py BEFORE AFTER (full commit hashes)")
    before, after = argv[1], argv[2]
    if set(before) == {"0"}:
        sys.exit("next_tag: no previous commit to compare against; tag by hand")
    root = os.getcwd()
    listing = subprocess.run(["deploy/release.sh", "--programs"], check=True,
                             capture_output=True, text=True).stdout
    go_list = subprocess.run(["go", "list", "-deps", "-f", "{{.Dir}}", *cmd_dirs(listing)],
                             check=True, capture_output=True, text=True).stdout
    packages = program_dirs(go_list, root)
    if not packages:
        sys.exit("next_tag: go list named no package of this repository")
    changed = git("diff", "--name-only", "--no-renames", before, after).splitlines()
    tags = git("tag", "--list", "v*").splitlines()
    head_tags = git("tag", "--points-at", after).splitlines()
    tag = decide(changed, tags, head_tags, packages)
    if tag:
        print(tag)


if __name__ == "__main__":
    main(sys.argv)
