#!/usr/bin/env python3
"""Decide whether a merge to main gets a release tag, and which.

A merge is tagged when it changed go.mod, go.sum, any file directly in a
Go package that a release program is built from (its own package or one it
imports), other than a _test.go file, any file such a package's
//go:embed patterns name, in a subdirectory too, or an input of the
release's shadow replay: a file under cmd/engine/testdata/shadow-replay/,
scripts/shadow-replay/engine-program.sh,
scripts/shadow-replay/replay-committed-logs.sh,
scripts/shadow-replay/verdict.py or
scripts/shadow-replay/write-release-result.sh (docs/manual/server.md,
"Tagging a release"). The programs are ti-release's one list, read with
`deploy/release.sh --programs`, the same list the release workflow builds,
so the two cannot drift. The next tag is the patch after the highest
vMAJOR.MINOR.PATCH tag anywhere in the repository (not only in AFTER's
history), v0.1.0 if there is none. Tags not in exactly that
form (no leading zeros, no suffix) are ignored when finding the highest.

The change is read from the commit of the highest version tag in AFTER's
history to AFTER, not from the push's BEFORE, so a merge whose own run was
cancelled, failed or never started is still seen by the next run. With no
version tag in AFTER's history there is no change to read: AFTER is tagged
whatever the push changed, so a dropped first release is not lost to a later
docs merge; its tag follows the rule above. A commit that a version tag
already contains (the tag is on it or on a later commit) gets no tag: a late
run for an older merge must never give it a version above a newer release's.
A commit that itself carries a version tag is named with that tag, so a
re-run can start a release that was never started.

Prints "create TAG" (tag AFTER and release it), "existing TAG" (AFTER is
already TAG; release it if that was never done), "check TAG" (AFTER needs no
tag; TAG, the highest version tag in its history, is released if it has no
release and none is on its way, so a release run that failed is started
again by the next merge's run), or nothing. Fails closed
(AGENTS.md rule 5): a change list, tag list or package list that cannot be
read is an error, never "no change"; and a vMAJOR.MINOR.PATCH tag that is
not an annotated tag on a commit of origin's main (what release.yml
releases) stops the run, naming it, until the owner deletes it: it is never
used, and never skipped, since either would steer or block later releases.

  next_tag.py BEFORE AFTER     run from the repository root
"""

import fnmatch
import json
import os
import re
import subprocess
import sys

SEMVER = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
BUILD_FILES = {"go.mod", "go.sum"}
# What the release's shadow replay reads besides the engine it built: the
# committed logs with their declarations, and the scripts that name the
# engine, replay the logs and record the result
# (docs/manual/shadow-replay.md, "In the release and nightly on main"). A
# merge that changes only these, such as a declared difference that clears a
# failed replay, must get a tag: the retry of the last tag replays that tag's
# own tree and would fail the same way.
REPLAY_FILES = {"scripts/shadow-replay/engine-program.sh",
                "scripts/shadow-replay/replay-committed-logs.sh",
                "scripts/shadow-replay/verdict.py",
                "scripts/shadow-replay/write-release-result.sh"}
REPLAY_DIRS = ("cmd/engine/testdata/shadow-replay/",)


class StrayTag(Exception):
    """A vMAJOR.MINOR.PATCH tag that is not an annotated tag on a commit on
    main. Only the owner can delete a release tag (the v* tag ruleset,
    docs/runbooks/lightsail-deployment.md, step 0), so the run stops until
    the owner has; using or skipping the tag would steer or block every
    later release."""


def parse(tag):
    m = SEMVER.fullmatch(tag)
    return tuple(int(x) for x in m.groups()) if m else None


def embedded(rel, patterns):
    """Whether the package-relative path rel is named by one of the
    //go:embed patterns: each pattern element matches one path element, and
    a pattern that names a directory takes everything under it. Matched by
    path, not by go list's EmbedFiles, so a file the merge deleted still
    counts. Files go itself leaves out of a directory (names starting with
    . or _) count too: a tag too many is safe, one too few is not (AGENTS.md
    rule 5)."""
    parts = rel.split("/")
    for pattern in patterns:
        elems = pattern.removeprefix("all:").split("/")
        if len(elems) <= len(parts) and all(
                fnmatch.fnmatchcase(p, e) for p, e in zip(parts, elems)):
            return True
    return False


def touches_build(path, packages):
    """packages maps each release package's directory to its //go:embed
    patterns."""
    if path in BUILD_FILES or path in REPLAY_FILES or path.startswith(REPLAY_DIRS):
        return True
    if path.endswith("_test.go"):
        return False
    if os.path.dirname(path) in packages:
        return True
    for d, patterns in packages.items():
        prefix = d + "/" if d else ""
        if patterns and path.startswith(prefix) and embedded(path[len(prefix):], patterns):
            return True
    return False


def highest(tags):
    """The highest vMAJOR.MINOR.PATCH tag of tags, or None."""
    versioned = [t for t in tags if parse(t)]
    return max(versioned, key=parse) if versioned else None


def decide(changed, tags, head_tags, containing_tags, package_dirs, base=None):
    """("create", tag) for a merge to tag, ("existing", tag) for a merge
    already tagged, ("check", base) for a merge that needs no tag, or None.
    base is the highest version tag in the merge's history, None when there
    is none, and changed is then None too: the first release is not read
    from any diff.
    head_tags are the tags on the merge itself,
    containing_tags those whose commit has the merge in its history (git
    counts the merge's own tags among them)."""
    own = highest(head_tags)
    if own:
        return ("existing", own)
    if highest(containing_tags):
        return None
    if changed is not None and not any(touches_build(p, package_dirs) for p in changed):
        return ("check", base) if base else None
    top = highest(tags)
    if not top:
        return ("create", "v0.1.0")
    major, minor, patch = parse(top)
    return ("create", f"v{major}.{minor}.{patch + 1}")


def stray_tags(refs, off_main):
    """(tag, reason) for each vMAJOR.MINOR.PATCH tag that is not an annotated
    tag on a commit (release.yml refuses any other) or whose commit is not on
    main. refs are `git for-each-ref` lines "NAME OBJECTTYPE PEELEDTYPE";
    off_main the tags whose commit main does not contain. Other tags are
    ignored here as they are when finding the highest."""
    found = []
    for line in refs.splitlines():
        if not line.strip():
            continue
        name, kind, *peeled = line.split()
        if not parse(name):
            continue
        if kind != "tag" or peeled != ["commit"]:
            found.append((name, "is not an annotated tag on a commit"))
        elif name in off_main:
            found.append((name, "is on a commit that is not on main"))
    return found


def refuse_stray(found):
    """Raise StrayTag naming every tag of found, if any."""
    if not found:
        return
    names = ", ".join(f"{t} {why}" for t, why in found)
    raise StrayTag(
        f"{names}. A release tag must be an annotated tag on a commit on main, and no "
        "tag is chosen while one that is not exists: the owner must delete it (only the "
        "owner can; git push origin :refs/tags/TAG), then re-run the newest failed "
        "\"Release tag\" run, which covers every merge since the last version tag "
        "(docs/manual/server.md, \"Tagging a release\").")


def cmd_dirs(listing):
    """The ./cmd packages of the programs `release.sh --programs` lists: a
    program is built from cmd/<its name without ti->
    (deploy/build-engine.sh)."""
    names = [line.split()[0] for line in listing.splitlines() if line.strip()]
    if not names:
        raise ValueError("the release program list is empty")
    return ["./cmd/" + n.removeprefix("ti-") for n in names]


def program_dirs(listing, root):
    """Repository-relative directory -> //go:embed patterns of each package
    in `go list -deps -json=Dir,EmbedPatterns` output (objects one after
    another), dropping packages outside the repository (the standard
    library, modules)."""
    root = root.rstrip("/")
    dirs = {}
    decoder = json.JSONDecoder()
    i = 0
    while True:
        while i < len(listing) and listing[i].isspace():
            i += 1
        if i == len(listing):
            return dirs
        pkg, i = decoder.raw_decode(listing, i)
        d = pkg["Dir"]
        if d == root:
            dirs[""] = pkg.get("EmbedPatterns") or []
        elif d.startswith(root + "/"):
            dirs[d[len(root) + 1:]] = pkg.get("EmbedPatterns") or []


def plan(before, after, package_dirs, cwd=None, main="refs/remotes/origin/main"):
    """decide() for the merge AFTER, reading the repository at cwd. BEFORE is
    only validated by the caller: the change is read from the last version
    tag, and with no version tag in AFTER's history nothing is read: AFTER is
    tagged. An empty package_dirs is an error. Any version tag that is not an
    annotated tag on a commit of main (the ref main, origin's main in the
    workflow's checkout) raises StrayTag before anything is decided.

    With cwd given, git runs without the caller's GIT_* variables: git obeys
    GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE and the like over the directory it
    runs in, so one set by a git hook or a linked worktree would make it read
    another repository than the one named."""
    env = None
    if cwd is not None:
        env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}

    def git(*args, text=True):
        return subprocess.run(["git", *args], cwd=cwd, check=True,
                              capture_output=True, text=text, env=env).stdout

    refs = git("for-each-ref", "--format=%(refname:strip=2) %(objecttype) %(*objecttype)",
               "refs/tags/v*")
    off_main = set(git("tag", "--list", "--no-merged", main, "v*").splitlines())
    refuse_stray(stray_tags(refs, off_main))
    tags = git("tag", "--list", "v*").splitlines()
    head_tags = git("tag", "--list", "--points-at", after, "v*").splitlines()
    containing = git("tag", "--list", "--contains", after, "v*").splitlines()
    base = highest(git("tag", "--list", "--merged", after, "v*").splitlines())
    if base:
        start = git("rev-parse", "--verify", f"refs/tags/{base}^{{commit}}").strip()
        paths = git("diff", "--name-only", "-z", "--no-renames", start, after, text=False)
        changed = [os.fsdecode(path) for path in paths.split(b"\0") if path]
    else:
        changed = None
    if not package_dirs:
        raise ValueError("the release package list is empty")
    return decide(changed, tags, head_tags, containing, package_dirs, base)


def failure(e):
    """The message for a command that failed: the command and the tool's own
    error text, which capture_output would otherwise keep out of the run's
    log."""
    cmd = " ".join(e.cmd) if isinstance(e.cmd, (list, tuple)) else str(e.cmd)
    detail = os.fsdecode(e.stderr or "").strip()
    return f"next_tag: {cmd} failed (exit {e.returncode})" + (f": {detail}" if detail else "")


def main(argv):
    try:
        run(argv)
    except subprocess.CalledProcessError as e:
        sys.exit(failure(e))


def run(argv):
    if len(argv) != 3 or not all(re.fullmatch(r"[0-9a-f]{40}", a) for a in argv[1:]):
        sys.exit("usage: next_tag.py BEFORE AFTER (full commit hashes)")
    before, after = argv[1], argv[2]
    root = os.getcwd()
    listing = subprocess.run(["deploy/release.sh", "--programs"], check=True,
                             capture_output=True, text=True).stdout
    go_list = subprocess.run(["go", "list", "-deps", "-json=Dir,EmbedPatterns", *cmd_dirs(listing)],
                             check=True, capture_output=True, text=True).stdout
    packages = program_dirs(go_list, root)
    if not packages:
        sys.exit("next_tag: go list named no package of this repository")
    try:
        result = plan(before, after, packages)
    except StrayTag as e:
        sys.exit(f"next_tag: {e}")
    if result:
        print(*result)


if __name__ == "__main__":
    main(sys.argv)
