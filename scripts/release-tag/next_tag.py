#!/usr/bin/env python3
"""Decide whether a merge to main gets a release tag, and which.

A merge is tagged when it changed go.mod, go.sum or any file directly in a
Go package that a release program is built from (its own package or one it
imports), other than a _test.go file (docs/manual/server.md, "Tagging a
release"). The programs are ti-release's one list, read with
`deploy/release.sh --programs`, the same list the release workflow builds,
so the two cannot drift. The next tag is the patch after the highest
vMAJOR.MINOR.PATCH tag, v0.1.0 if there is none. Tags not in exactly that
form (no leading zeros, no suffix) are ignored when finding the highest.

The change is read from the commit of the highest version tag in AFTER's
history to AFTER, not from the push's BEFORE, so a merge whose own run was
cancelled, failed or never started is still seen by the next run. With no
version tag in AFTER's history there is no change to read: AFTER is tagged
whatever the push changed, so a dropped first release is not lost to a later
docs merge. The tag is the next patch after the highest version tag anywhere
in the repository, v0.1.0 if there is none. A commit that a version tag already contains (the tag is on it or on a later commit) gets
no tag: a late run for an older merge must never give it a version above a
newer release's. A commit that itself carries a version tag is named with
that tag, so a re-run can start a release that was never started.

Prints "create TAG" (tag AFTER and release it), "existing TAG" (AFTER is
already TAG; release it if that was never done), or nothing. Fails closed
(AGENTS.md rule 5): a change list, tag list or package list that cannot be
read is an error, never "no change".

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


def highest(tags):
    """The highest vMAJOR.MINOR.PATCH tag of tags, or None."""
    versioned = [t for t in tags if parse(t)]
    return max(versioned, key=parse) if versioned else None


def decide(changed, tags, head_tags, containing_tags, package_dirs):
    """("create", tag) for a merge to tag, ("existing", tag) for a merge
    already tagged, or None. changed is None when no version tag is in the
    merge's history: the first release is then not read from any diff.
    head_tags are the tags on the merge itself,
    containing_tags those whose commit has the merge in its history (git
    counts the merge's own tags among them)."""
    own = highest(head_tags)
    if own:
        return ("existing", own)
    if highest(containing_tags):
        return None
    if changed is not None and not any(touches_build(p, package_dirs) for p in changed):
        return None
    top = highest(tags)
    if not top:
        return ("create", "v0.1.0")
    major, minor, patch = parse(top)
    return ("create", f"v{major}.{minor}.{patch + 1}")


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


def plan(before, after, package_dirs, cwd=None):
    """decide() for the merge AFTER, reading the repository at cwd. BEFORE is
    only validated by the caller: the change is read from the last version
    tag, and with no version tag in AFTER's history nothing is read: AFTER is
    tagged. An empty package_dirs is an error."""

    def git(*args):
        return subprocess.run(["git", *args], cwd=cwd, check=True,
                              capture_output=True, text=True).stdout

    tags = git("tag", "--list", "v*").splitlines()
    head_tags = git("tag", "--list", "--points-at", after, "v*").splitlines()
    containing = git("tag", "--list", "--contains", after, "v*").splitlines()
    base = highest(git("tag", "--list", "--merged", after, "v*").splitlines())
    if base:
        start = git("rev-parse", "--verify", f"refs/tags/{base}^{{commit}}").strip()
    else:
        start = None
    changed = (git("diff", "--name-only", "--no-renames", start, after).splitlines()
               if start else None)
    if not package_dirs:
        raise ValueError("the release package list is empty")
    return decide(changed, tags, head_tags, containing, package_dirs)


def main(argv):
    if len(argv) != 3 or not all(re.fullmatch(r"[0-9a-f]{40}", a) for a in argv[1:]):
        sys.exit("usage: next_tag.py BEFORE AFTER (full commit hashes)")
    before, after = argv[1], argv[2]
    root = os.getcwd()
    listing = subprocess.run(["deploy/release.sh", "--programs"], check=True,
                             capture_output=True, text=True).stdout
    go_list = subprocess.run(["go", "list", "-deps", "-f", "{{.Dir}}", *cmd_dirs(listing)],
                             check=True, capture_output=True, text=True).stdout
    packages = program_dirs(go_list, root)
    if not packages:
        sys.exit("next_tag: go list named no package of this repository")
    result = plan(before, after, packages)
    if result:
        print(*result)


if __name__ == "__main__":
    main(sys.argv)
