#!/usr/bin/python3 -I
"""One automatic install, including its health checks (docs/manual/server.md, "Automatic installs")."""
import argparse
import datetime as dt
import fcntl
from http.client import HTTPException
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from urllib.request import build_opener, HTTPRedirectHandler, ProxyHandler

HERE = Path(__file__).resolve().parent
RELEASE = Path("/usr/local/sbin/ti-release")
BIN = Path("/opt/trend-investing/bin")
API = "https://api.github.com/repos/richard-whittemore/TrendInvesting/releases"
DASHBOARD = "http://127.0.0.1:8088/"  # deploy/systemd/ti-dashboard.service
PAGE_LIMIT = 8 << 20
CONTEXT = "TI_AUTO_INSTALL"
# In particular, never inherit ti-release's rehearsal settings, credentials,
# shell startup files or a caller's search path.
ENV = {"PATH": "/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/bin:/usr/local/sbin", "LC_ALL": "C", "HOME": "/root"}


class Failure(Exception):
    """A short reason safe for the failed-unit page."""


class Arguments(argparse.ArgumentParser):
    def error(self, message):
        self.exit(1, "auto-install: invalid arguments, see --help\n")


def trusted(path, label, executable=False):
    """Check the code and the directories from which root will read it."""
    try:
        path = Path(path).resolve(strict=True)
        for part in (path, *path.parents):
            info = part.stat()
            if info.st_uid not in (0, os.geteuid()):
                raise Failure(f"{label} has an untrusted owner")
            if info.st_mode & 0o022 and not (part != path and info.st_mode & stat.S_ISVTX):
                raise Failure(f"{label} or its folder is writable by others")
        if not path.is_file():
            raise Failure(f"{label} is not a file")
        if executable and (path.stat().st_uid != os.geteuid() or not os.access(path, os.X_OK)):
            raise Failure(f"unusable {label}")
        return str(path)
    except OSError:
        raise Failure(f"cannot read {label}") from None


def check_clock(args):
    if args.now is not None:
        target = Path(shutil.which(args.release, path=ENV["PATH"]) or args.release)
        if target.resolve() == RELEASE.resolve() or (RELEASE.exists() and target.samefile(RELEASE)):
            raise Failure("--now is for rehearsals only")


def load_decision(args):
    path = trusted(args.decision, "decision")
    spec = importlib.util.spec_from_file_location("auto_install", path)
    decision = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(decision)
    return decision


def query(command, *flags, timeout=6):
    """Read-only commands. A failed lookup never supplies part of an answer."""
    try:
        return subprocess.run([command, *flags], check=True, timeout=timeout, env=ENV,
                              stdin=subprocess.DEVNULL, capture_output=True, encoding="utf-8").stdout
    except (OSError, subprocess.SubprocessError, UnicodeError):
        what = "systemd" if flags[0] == "list-units" else f"ti-release {flags[0]}"
        raise Failure(f"could not ask {what}") from None


def snapshot(args, decision):
    programs = query(args.release, "--programs")
    installed = query(args.release, "--installed")
    classes = decision.pairs(programs, "program")
    tags = decision.pairs(installed, "installed")
    for name in ("ti-engine", "operator"):
        if name in classes and classes[name] != "engine":
            raise Failure(f"unexpected class for {name}")
    now = (dt.datetime.now(dt.timezone.utc) if args.now is None else
           dt.datetime.fromisoformat(args.now.replace("Z", "+00:00")))
    return programs, installed, classes, tags, now


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def bounded(operation, seconds, reason):
    """Limit pagination and slow reads. Blocking DNS can delay Python's handler."""
    def expired(*_):
        # Socket retries catch OSError, including TimeoutError.
        raise Failure(reason)

    previous = signal.signal(signal.SIGALRM, expired)
    try:
        signal.setitimer(signal.ITIMER_REAL, seconds, min(seconds, 1))
        return operation()
    except Failure:
        raise
    except Exception:
        raise Failure(reason) from None
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, previous)


def unique_fields(fields):
    record = dict(fields)
    if len(record) != len(fields):
        raise Failure("duplicate field in GitHub release listing")
    return record


def newest(api, decision, open_url):
    # Follow pagination on the same endpoint. Publication order need not
    # agree with numeric order. Never select from a partial listing.
    versions = {}
    for page in range(1, 101):
        with open_url(f"{api}?per_page=100&page={page}", timeout=5) as response:
            body = response.read(PAGE_LIMIT + 1)
            if response.status != 200 or len(body) > PAGE_LIMIT:
                raise Failure("GitHub release listing failed or too large")
            length = response.headers.get("Content-Length")
            if length is not None and int(length) != len(body):
                raise Failure("incomplete GitHub release listing")
            releases = json.loads(body.decode("utf-8"), object_pairs_hook=unique_fields)
            if not isinstance(releases, list) or not releases or len(releases) > 100:
                raise Failure("empty or invalid GitHub release listing")
            for release in releases:
                if type(release["draft"]) is not bool or type(release["prerelease"]) is not bool:
                    raise Failure("invalid GitHub release flags")
                if release["draft"] or release["prerelease"]:
                    continue
                if "published_at" in release:
                    published = dt.datetime.fromisoformat(release["published_at"].replace("Z", "+00:00"))
                    if published.utcoffset() is None:
                        raise Failure("invalid GitHub publication time")
                tag = release["tag_name"]
                if len(tag) > 64:
                    raise Failure("invalid GitHub release tag")
                versions[decision.version(tag, "GitHub tag")] = tag
            if 'rel="next"' not in response.headers.get("Link", ""):
                if not versions:
                    raise Failure("no published GitHub release")
                return versions[max(versions)]
    raise Failure("GitHub release listing exceeds 100 pages")


def failed_units(args):
    output = query(args.systemctl, "list-units", "--state=failed", "--plain", "--no-legend", "--no-pager", "--full")
    units = set()
    for line in output.splitlines():
        fields = line.split()
        if len(fields) < 4 or fields[2] != "failed":
            raise Failure("unreadable systemd failed-unit list")
        units.add(fields[0])
    return units


# deploy/systemd, including start-gateway.sh and ti-data@'s ranker.
UNIT_PROGRAM = {
    "ti-dashboard.service": "ti-dashboard",
    "ti-reporter@.service": "ti-reporter",
    "ti-unit-failed@.service": "ti-reporter",
    "ti-data@.service": "universe-rank",
    "ti-gateway.service": "ti-gateway-start",
    "ti-gateway@.service": "ti-gateway-start",
    "ti-gateway-heal@.service": "ti-gateway-heal",
}


def check_start(name):
    # cmd/gateway-start ignores arguments and would start the Gateway.
    if name == "ti-gateway-start":
        return
    subcommand = {"journal-query": ["orders"], "operator": ["approve"]}.get(name, [])
    command = [str(BIN / name), *subcommand, "-h"]
    # cmd/gateway-heal uses flag.ExitOnError. The others return flag.ErrHelp
    # to main, which prints it and exits 1.
    heal = name == "ti-gateway-heal"
    usage = command[0] if heal else " ".join([name.removeprefix("ti-"), *subcommand])
    try:
        result = subprocess.run(command, timeout=5, env=ENV, stdin=subprocess.DEVNULL,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        if result.returncode == (0 if heal else 1) and result.stdout.startswith(f"Usage of {usage}:".encode()):
            return
    except (OSError, subprocess.SubprocessError):
        pass
    raise Failure(f"{name} failed its start check")


def health(args, decision, tag, replaced, before, open_url):
    try:
        tags = decision.pairs(query(args.release, "--installed"), "installed")
    except decision.Refused:
        raise Failure("unreadable installed tags") from None
    for name in replaced:
        if name != "operator" and tags.get(name) != tag:
            raise Failure(f"{name} is not on {tag}")
        check_start(name)

    def dashboard():
        while True:
            try:
                with open_url(args.dashboard, timeout=5) as response:
                    if response.status == 200:
                        return
            except (OSError, HTTPException):
                pass
            time.sleep(1)

    bounded(dashboard, 30, "dashboard did not return HTTP 200")
    new = sorted(failed_units(args) - before)
    for unit in new:
        template = re.sub(r"@.+\.service$", "@.service", unit)
        if UNIT_PROGRAM.get(template) in replaced:
            names = ", ".join([unit, *(other for other in new if other != unit)])
            raise Failure(f"new failed units: {names[:105]}")
    return new


def check_status(args):
    # --installed can look complete even while release.sh's durable
    # installing marker or a stale lock still needs the owner's attention.
    status = query(args.release, "--status", timeout=20).splitlines()

    def field(name):
        values = [line.partition(":")[2].strip() for line in status if line.startswith(name + ":")]
        if len(values) != 1:
            raise Failure("unreadable ti-release --status")
        return values[0]

    current, previous = field("current"), field("previous")
    if (field("lock") != "none" or field(".replaced") != "none"
            or (current and current == previous) or any("UNFINISHED" in line for line in status)):
        raise Failure("busy or unfinished release, check sudo ti-release --status")
    return current


def redact(line):
    line = re.sub(r"(?i)https?://\S+|(?:gh[pousr]_|github_pat_)\w+", "[redacted]", line)
    return re.sub(r"(?i)\b(?:authorization|bearer|\w*token|password|\w*secret|api[_-]?key)\b.*",
                  "[redacted]", line)


def release(command, env):
    result = subprocess.run(command, env=env, stdin=subprocess.DEVNULL,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    for line in result.stdout.decode("utf-8", "replace").splitlines():
        print(redact(line), file=sys.stderr, flush=True)
    return result


def release_error(result):
    # Only report ti-release's own diagnosis. Tool output can include
    # credentials and remote response bodies (server manual, "A failed unit").
    lines = result.stdout.decode("utf-8", "replace").splitlines()
    reasons = [line for line in lines if line.startswith("ti-release: ")]
    if not reasons:
        return f"ti-release exited {result.returncode}"
    alerts = [line for line in reasons if "ALERT:" in line]
    reason = next((line for line in alerts if "ALERT: the maintenance window" not in line),
                  alerts[0] if alerts else reasons[-1])
    return f"ti-release exited {result.returncode}, {reason.removeprefix('ti-release: ')}"


def page_reason(error):
    if not isinstance(error, Failure):
        return f"refused ({type(error).__name__})"
    reason = " ".join(str(error).split())
    return redact(reason)[:220]


def flush_folder(path):
    parent = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(parent)
    finally:
        os.close(parent)


def failed_tag(path, decision):
    try:
        info = path.lstat()
        if stat.S_ISREG(info.st_mode) and info.st_size <= 65:
            data = path.read_bytes()
            tag = data[:-1].decode("ascii", "replace")
            if data.endswith(b"\n") and decision.TAG.fullmatch(tag):
                return tag
    except FileNotFoundError:
        return None
    except OSError:
        pass
    raise Failure("unreadable failed tag record")


def record_failure(path, tag):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as record:
        record.write((tag + "\n").encode())
        record.flush()
        os.fsync(record.fileno())
    os.replace(record.name, path)
    flush_folder(path)


def mark(lock, tag):
    """A nonempty file blocks a later run even after the OS releases the lock."""
    lock.seek(0)
    lock.truncate()
    lock.write(tag.encode())
    os.fsync(lock.fileno())
    if tag:
        # A power cut must not lose a newly created file's directory entry.
        flush_folder(Path(lock.name))


def rollback(args, tag):
    try:
        if check_status(args) != tag:
            raise Failure("wrong current tag")
    except Failure:
        raise Failure(f"{tag} release changed meanwhile or status unsafe, no rollback, check sudo ti-release --status") from None
    try:
        return release([args.release, "--rollback"], ENV).returncode == 0
    except OSError:
        return False


def install(args, lock, record, decision, tag, permitted, replaced, auto_only, open_url):
    before = failed_units(args)
    command = [args.release]
    if auto_only:
        command.append("--auto-only")
    command.extend(["--confirm", args.confirm, tag])
    # Only this invocation receives the settings. --confirm and --engine
    # are mutually exclusive in ti-release (server manual, "Asking again before the swap").
    settings = dict(tag=tag, release=args.release, decision=args.decision, calendar=args.calendar,
                    kill_switch=args.kill_switch, now=args.now, engine=False)
    mark(lock, tag)
    result = release(command, {**ENV, CONTEXT: json.dumps(settings)})
    if result.returncode:
        # release.sh announces both put_back paths (install and save failure).
        prefix = f"ti-release: {tag} ".encode()
        final = f"ti-release: release {tag} not ".encode()
        if any((line.startswith(prefix) and b"; putting " in line and line.endswith(b" back"))
               or (line.startswith(final) and b" was put back" in line)
               for line in result.stdout.splitlines()):
            record_failure(record, tag)
        if result.returncode > 0:
            mark(lock, "")
        if result.returncode == decision.HELD:
            return f"held {tag} before the swap"
        raise Failure(release_error(result))
    if f"ti-release: {tag} is already installed; nothing to do".encode() in result.stdout.splitlines():
        mark(lock, "")
        return f"{tag} already installed"

    repaired = re.search(rb"(?m)^ti-release: +operator: changed\b", result.stdout)
    if repaired:
        replaced.append("operator")
    try:
        unrelated = health(args, decision, tag, replaced, before, open_url)
    except Exception as error:
        reason = str(error) if isinstance(error, Failure) else "unreadable health check"
        try:
            record_failure(record, tag)
        except OSError:
            reason += ", failed tag could not be saved"
            saved = False
        else:
            saved = True
        worked = rollback(args, tag)
        if worked and saved:
            mark(lock, "")
        outcome = "succeeded for all programs moved since the previous build" if worked else "failed"
        raise Failure(f"{tag} {reason}, rollback {outcome}") from None

    mark(lock, "")
    summary = f"installed {tag} for {', '.join(permitted)}"
    if repaired:
        summary += ", put operator back on the installed engine's own build"
    if unrelated:
        summary += ", other newly failed units: " + ", ".join(unrelated)
    return summary


def run(args, open_url):
    check_clock(args)
    decision = load_decision(args)
    try:
        return attempt(args, decision, open_url)
    except decision.Refused as error:
        # Keep the reason, never a quoted line of malformed input.
        reason = re.sub(r"""(?<!\w)('[^']*'|"[^"]*")""", "(invalid)", str(error))
        raise Failure(reason.split(": ", 1)[0]) from None


def attempt(args, decision, open_url):
    if decision.kill_switch_present(args.kill_switch):
        return "held by the kill switch"
    args.calendar = trusted(args.calendar, "NYSE calendar")
    args.confirm = trusted(args.confirm, "confirm program", executable=True)
    with open(args.lock, "a+b", buffering=0) as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return "held, another automatic install is running"
        if os.fstat(lock.fileno()).st_size:
            raise Failure("unfinished automatic install, check sudo ti-release --status")
        check_status(args)
        record = Path(args.lock + ".failed")
        failed = failed_tag(record, decision)
        tag = bounded(lambda: newest(args.api, decision, open_url), 120, "unreadable GitHub release listing")
        if failed and decision.version(tag, "GitHub tag") <= decision.version(failed, "failed tag"):
            return f"skipped {tag}, {failed} failed previously, waiting for a higher tag"
        programs, installed, classes, tags, now = snapshot(args, decision)
        code, permitted, reason = decision.decide(now, tag, installed, programs, args.calendar, args.kill_switch)
        if code == decision.NOTHING_TO_DO:
            return f"nothing to do for {tag}"
        if code == decision.HELD:
            return f"held {tag}, {reason}"
        if code != decision.MAY_INSTALL or not permitted:
            raise Failure("decision refused installation")
        weekend = {name for name, kind in classes.items() if kind == "weekend"}
        auto_only = bool(weekend) and not weekend.intersection(permitted)
        # ti-release replaces a whole class. Excluding a due weekend program
        # here would turn a partial install into a spurious health rollback.
        replaced = []
        for name, kind in classes.items():
            if kind == "engine" or (auto_only and kind == "weekend"):
                continue
            if name not in permitted and tags[name] != tag:
                raise Failure(f"installing {tag} would downgrade {name}")
            replaced.append(name)
        replaced.sort(key=lambda name: name != "ti-reporter")
        return install(args, lock, record, decision, tag, permitted, replaced, auto_only, open_url)


def main(argv=None, *, open_url=None):
    parser = Arguments(description=__doc__, allow_abbrev=False)
    parser.add_argument("--decision", default=str(HERE / "auto_install.py"))
    parser.add_argument("--confirm", default=str(HERE / "auto_install_confirm.py"))
    parser.add_argument("--calendar", default="/opt/trend-investing/adapter/adapter/marketdata/nyse_calendar.py")
    parser.add_argument("--kill-switch", default="/etc/trend-investing/no-auto-install")
    parser.add_argument("--lock", default="/opt/trend-investing/auto-install.lock")
    parser.add_argument("--release", default=str(RELEASE))
    parser.add_argument("--systemctl", default="/usr/bin/systemctl")
    parser.add_argument("--api", default=API)
    parser.add_argument("--dashboard", default=DASHBOARD)
    parser.add_argument("--now", help="fixed ISO time with offset for rehearsals only")
    args = parser.parse_args(argv)
    try:
        summary = run(args, open_url or build_opener(ProxyHandler({}), NoRedirect()).open)
    except (Exception, SystemExit) as error:
        print(f"auto-install: {page_reason(error)}", file=sys.stderr)
        return 1
    print(f"auto-install: {summary}")
    return 0


if __name__ == "__main__":
    sys.dont_write_bytecode = True
    os.environ.clear()
    os.environ.update(ENV)
    sys.exit(main())
