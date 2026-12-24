#!/usr/bin/env python3
"""Package 4.5: the copies of the journal and of the forge get to the recovery store by themselves,
a restore from them alone works, and somebody hears when a copy is missing or too old.

    tests/m4/m4_05_backups.py         # about 25 minutes

The database, the forge and the store are the test's own, with the settings of the lab's, so the
lab goes on beside it. Only the monitoring, which is also the test's own, needs the lab's cluster.
m4_05_restore.py then shows the same with the lab's real copies on the other computer.
"""
import atexit
import base64
import json
import os
import pathlib
import secrets
import shutil
import threading
import time
import types
import urllib.request

import psycopg
import yaml

from monitoring import FIGURES, Fault, Monitoring, lab
import forge
from journal import EPOCH
from lib import ROOT, check, evidence, main, run, until
from test_schema import migrate

SERVICES = yaml.safe_load((ROOT / "deploy" / "local" / "compose.yaml").read_text())["services"]
NAME, ME = f"sanad-m405-{forge.RUN}", f"{os.getuid()}:{os.getgid()}"
WORK = ROOT / "lab" / "m4" / "backups" / forge.RUN
SMALL = pathlib.Path(f"/run/user/{os.getuid()}", NAME)          # on a disk in memory, with a room of about 1 GB
DAY = 24 * 3600


# --- a second database and a second forge -----------------------------------------------
class Service:
    """A container with the image and the settings of deploy/local/compose.yaml, on a volume of its own."""

    def __init__(self, service, prefix, *more):
        self.name, self.address = f"{prefix}_{service}", None
        s = SERVICES[service]
        env = [word for k, v in s.get("environment", {}).items() for word in ("-e", f"{k}={v}")]
        run("docker", "run", "-d", "--name", self.name, "--memory", "384m", "--memory-swap", "384m", *env, "-p", f"127.0.0.1::{self.PORT}",
            "-v", f"{self.name}:{self.FOLDER}", *more, s["image"], *[word.replace("$$", "$") for word in s.get("command", [])])
        atexit.register(run, "docker", "volume", "rm", self.name, ok=False)
        atexit.register(run, "docker", "rm", "-f", self.name, ok=False)

    @property
    def host(self):
        """Docker chooses another port with every start, so whoever gets no answer sets address to None."""
        self.address = self.address or "127.0.0.1:" + run("docker", "port", self.name, str(self.PORT)).splitlines()[0].rsplit(":", 1)[1]
        return self.address

    def runs(self):
        return run("docker", "inspect", "--format", "{{.State.Running}}", self.name) == "true"


class Database(Service):
    PORT, FOLDER = 5432, "/var/lib/postgresql"

    def __init__(self, prefix, recovery):
        self.recovery = recovery
        (recovery / "wal").mkdir(parents=True, exist_ok=True)
        super().__init__("database", prefix, "--user", ME, "-v", f"{recovery}:/recovery", "-v", f"{PASSWORD}:/run/secrets/database:ro")

    def connect(self):
        return psycopg.connect(f"postgresql://postgres:{PASSWORD.read_text()}@{self.host}/platform", autocommit=True, connect_timeout=5)

    def ready(self, timeout=60):
        """Waits for a server that accepts writes. The first start of the image restarts once, so ask twice."""
        def answers():
            for _ in range(2):
                with self.connect() as db:
                    if db.execute("SELECT pg_is_in_recovery()").fetchone()[0]:
                        return False
                time.sleep(0.2)
            return True
        until(answers, f"{self.name} to accept writes", timeout, 0.1)
        return self.connect()


class Forge(Service):
    PORT, FOLDER = 3000, "/var/lib/gitea"

    def __init__(self, prefix):
        super().__init__("forge", prefix)

    def api(self, method, path, body=None, who="operator"):
        try:
            return forge.api(who, method, path, body, password=PASSWORD.read_text(), host=self.host)
        except OSError:
            self.address = None
            raise

    def must(self, *args, **more):
        return forge.must(self.api(*args, **more)).json

    def ready(self, timeout=60):
        until(lambda: self.api("GET", "/version").ok or self.api("GET", "/version").status == 401, "the forge", timeout, 0.1)

    def fill(self):
        """Two people, a repository, and a proposal that one of them has approved."""
        self.ready()
        run("docker", "exec", self.name, "forgejo", "admin", "user", "create", "--admin", "--username", "operator", "--email", "operator@platform.invalid",
            "--password", PASSWORD.read_text(), "--must-change-password=false")
        for name in ("dana", "mona"):
            self.must("POST", "/admin/users", {"username": name, "email": f"{name}@platform.invalid", "password": PASSWORD.read_text(), "must_change_password": False})
        self.must("POST", "/orgs", {"username": "team"})
        self.must("POST", "/orgs/team/repos", {"name": "apps", "auto_init": True, "default_branch": "main", "private": True})
        self.api("PUT", "/repos/team/apps/collaborators/mona", {"permission": "write"})
        self.must("POST", "/repos/team/apps/contents/web.yaml", {"content": base64.b64encode(b"image: a\n").decode(), "message": "web", "new_branch": "web"})
        self.must("POST", "/repos/team/apps/pulls", {"head": "web", "base": "main", "title": "web"})
        self.must("POST", "/repos/team/apps/pulls/1/reviews", {"event": "APPROVED", "body": "good"}, who="mona")

    def picture(self):
        """What must survive a restore. The file grows with every write of the writer below."""
        commits, page = [], 1
        while more := self.must("GET", f"/repos/team/apps/commits?sha=main&limit=50&page={page}&stat=false&files=false"):
            commits, page = commits + [c["commit"]["message"].strip() for c in more], page + 1
        return {"accounts": sorted((u["id"], u["login"], u["is_admin"]) for u in self.must("GET", "/admin/users")),
                "reviews": [(r["user"]["login"], r["state"], r["commit_id"]) for r in self.must("GET", "/repos/team/apps/pulls/1/reviews")],
                "commits": commits}


# --- work that goes on while the copies are made ----------------------------------------
class Writer(threading.Thread):
    """Does something numbered again and again, and remembers when each one was confirmed."""

    def __init__(self, write, pause):
        super().__init__(daemon=True)
        self.write, self.pause, self.confirmed, self.failed, self.stopping, self.number = write, pause, {}, [], threading.Event(), 0
        self.start()

    def run(self):
        while not self.stopping.wait(self.pause):
            self.number += 1
            try:
                self.write(self.number)
                self.confirmed[self.number] = time.monotonic()
            except Exception:                                       # the forge is away for its copy
                self.failed.append(time.monotonic())

    def stop(self):
        self.stopping.set()
        self.join()


def copies(store, kind=""):
    folder = store / "backups"
    return sorted(f.name for f in folder.iterdir() if f.name.startswith(kind) and f.is_file()) if folder.exists() else []


def backup(store=None, data=None, label="", **options):
    """The program as `make platform` starts it, with the containers of this test."""
    chosen = {"store": f"{store or STORE}/backups", "log": database.recovery / "wal", "data": data or WORK / "work", "database_container": database.name, "forge_container": gitea.name}
    return lab.Process("backup", label, **{**chosen, **options})


def figure(name, **labels):
    """One figure of the running process, or None."""
    with urllib.request.urlopen(f"http://127.0.0.1:{FIGURES + 4}/metrics", timeout=5) as answer:
        for line in answer.read().decode().splitlines():
            if line.startswith(name) and all(f'{k}="{v}"' in line for k, v in labels.items()):
                return float(line.rsplit(" ", 1)[1])


@check("a database and a forge of their own are at work")
def _():
    global database, gitea, rows, commits, link, STORE, PASSWORD
    lab.build("backup")
    STORE, PASSWORD = WORK / "store", WORK / "password"
    for folder in (STORE, SMALL):
        folder.mkdir(parents=True, mode=0o700)
        atexit.register(shutil.rmtree, folder, True)
    PASSWORD.touch(mode=0o600)
    PASSWORD.write_text(secrets.token_hex(20))
    gitea, database = Forge(f"{NAME}-old"), Database(f"{NAME}-old", WORK / "recovery")
    link = database.ready()
    migrate(link)
    link.execute("INSERT INTO platform.platform_state (recovery_epoch, ledger_commit, write_mode) VALUES (%s, 'none', 'open')", [EPOCH])
    link.execute("CREATE TABLE captured (n bigint PRIMARY KEY)")
    gitea.fill()
    rows = Writer(lambda n: link.execute("INSERT INTO captured VALUES (%s)", [n]), 0.25)
    text = lambda n: {"content": base64.b64encode(f"{n}\n".encode()).decode(), "message": f"{n}"}
    commits = Writer(lambda n: gitea.must("POST", f"/repos/team/apps/contents/n{n}", text(n)), 0.5)


# --- the copies, and the loss of the computer ---------------------------------------------
@check("the first copies of both are made at once, and the forge stands still only for its own")
def _():
    global keeper, began
    time.sleep(3)
    keeper, began = backup(metrics=f"127.0.0.1:{FIGURES + 4}").start(), time.monotonic()
    until(lambda: copies(STORE, "base.") and copies(STORE, "forge."), "both copies", 90, 0.2)
    took = time.monotonic() - began
    until(lambda: max(commits.confirmed.values()) > max(commits.failed, default=time.monotonic()), "the forge to work again", 60, 0.1)
    assert commits.failed, "the forge was copied while it worked"
    before = max(t for t in commits.confirmed.values() if t < min(commits.failed))
    after = min(t for t in commits.confirmed.values() if t > max(commits.failed))
    assert after - before < 30 and not rows.failed, (after - before, rows.failed)
    return f"after {took:.0f} s. The forge took no commit for {after - before:.1f} s, and the journal missed nothing"


@check("this computer is lost at the worst moment, shortly before a file of the log is finished")
def _():
    global lost, gone
    wal = database.recovery / "wal"
    files = lambda: {f.name for f in wal.iterdir() if f.suffix == ".gz"}
    until(lambda: len(copies(STORE, "log.")) >= 2, "two files of the log in the store", 200, 0.5)
    known = files()
    until(lambda: files() - known, "the next one", 90, 0.05)
    time.sleep(57)
    keeper.stop(kill=True)
    lost = time.monotonic()
    gone = {name: (STORE / "backups" / name).stat().st_size for name in copies(STORE)}
    rows.stop()
    commits.stop()
    entries = keeper.entries()
    bad = [e for e in entries if e["level"] != "INFO"]
    assert not bad, bad
    return f"the store has {len(copies(STORE, 'log.'))} files of the log and {sum(gone.values()) / 1e6:.0f} MB"


def restore(prefix, folder, **options):
    folder.mkdir(parents=True, exist_ok=True)
    for service in ("database", "forge"):
        atexit.register(run, "docker", "volume", "rm", f"{prefix}_{service}", ok=False)
    return run(lab.BIN / "backup", f"-store={STORE}/backups", f"-log={folder}", f"-restore={prefix}", f"-database-image={SERVICES['database']['image']}",
               f"-forge-image={SERVICES['forge']['image']}", f"-forge-copy={folder}/forge-copy", *(f"-{k.replace('_', '-')}={v}" for k, v in options.items()), ok=False)


@check("a new database and a new forge from the store alone hold everything that had got there")
def _():
    global restored
    started = time.monotonic()
    out = restore(f"{NAME}-new", WORK / "new" / "wal")
    assert out.returncode == 0, out.stdout + out.stderr
    new = Database(f"{NAME}-new", WORK / "new")
    db = new.ready(120)
    other = Forge(f"{NAME}-new")
    other.ready()
    took = time.monotonic() - started
    there = [n for (n,) in db.execute("SELECT n FROM captured ORDER BY n").fetchall()]
    confirmed = {n: t for n, t in rows.confirmed.items() if t < lost}
    missing = [n for n in confirmed if n not in set(there)]
    seconds = lost - confirmed[min(missing)] if missing else 0
    assert there == list(range(1, len(there) + 1)), "rows are missing in the middle"
    assert 40 < seconds <= 80, f"{seconds:.0f} s are lost"
    assert db.execute("SELECT recovery_epoch FROM platform.platform_state").fetchone()[0] == EPOCH
    db.execute("INSERT INTO captured VALUES (0)")                                   # it is a working server

    now, then = gitea.picture(), other.picture()
    evidence("forge.json").write_text(json.dumps({"now": now, "restored": then}, indent=1))
    stopped = min(commits.failed)
    kept = [str(n) for n, t in sorted(commits.confirmed.items(), reverse=True) if t < stopped]
    # The first commit came with the repository, and the last one can be there although its answer got lost.
    assert then["commits"][-len(kept) - 1:-1] == kept and len(then["commits"]) <= len(kept) + 2, (then["commits"][:3], kept[:3], len(then["commits"]), len(kept))
    assert {**now, "commits": 0} == {**then, "commits": 0}, "the restored forge differs, see forge.json"
    restored = f"{NAME}-new"
    for service in (new, other):
        run("docker", "rm", "-f", service.name)
    return f"ready after {took:.0f} s. {len(there)} rows and {len(kept)} commits are there, and {seconds:.0f} s of rows are lost"


@check("a restore never touches what is there, and refuses a log with a gap")
def _():
    again = restore(restored, WORK / "again")
    assert again.returncode and "exists already" in again.stdout, again.stdout
    log = copies(STORE, "log.")
    (STORE / "backups" / log[1]).rename(WORK / log[1])
    try:
        refused = restore(f"{NAME}-gap", WORK / "gap")
        assert refused.returncode and "the log has a gap: 1 files are missing" in refused.stdout, refused.stdout
        assert run("docker", "volume", "ls", "-q", "--filter", f"name={NAME}-gap") == ""
        # The disk of the lost computer can still have the file.
        shutil.copy(database.recovery / "wal" / log[1].split(".", 2)[2], WORK / "gap")
        helped = restore(f"{NAME}-gap", WORK / "gap")
        assert helped.returncode == 0, helped.stdout + helped.stderr
    finally:
        (WORK / log[1]).rename(STORE / "backups" / log[1])


# --- the process ends at a bad moment ---------------------------------------------------
@check("the process is killed while the forge stands still, and the next one starts it again")
def _():
    victim = backup(label="-killed", once="true").start()
    until(lambda: not gitea.runs(), "the forge to stop", 60, 0.01)
    victim.stop(kill=True)
    time.sleep(12)                                                                  # Docker ends the stop by itself
    assert not gitea.runs(), "somebody else has started the forge"
    started = time.monotonic()
    next_one = backup(label="-next").start()
    until(gitea.runs, "the forge to run again", 10, 0.05)
    took = time.monotonic() - started
    next_one.stop()
    gitea.ready()
    return f"after {took:.1f} s"


@check("a process that is asked to end in that moment starts the forge first")
def _():
    ending = backup(label="-ending", once="true").start()
    until(lambda: not gitea.runs(), "the forge to stop", 60, 0.01)
    ending.stop()
    assert gitea.runs(), "the forge stands still"
    assert not (WORK / "work" / "forge-is-stopped").exists()
    gitea.ready()


@check("the database has just started, and its log leaves as fast as always")
def _():
    """PostgreSQL itself would look only after five minutes whether a file is old enough."""
    global link
    known = {f.name for f in (database.recovery / "wal").iterdir()}
    running = backup(label="-started").start()
    run("docker", "restart", "-t", "30", database.name, timeout=90)
    started = time.monotonic()
    database.address = None
    link = database.ready()
    link.execute("INSERT INTO captured VALUES (-3)")                                # two later checks write -1 and -2
    [(file,)] = link.execute("SELECT pg_walfile_name(pg_current_wal_insert_lsn())").fetchall()
    assert f"{file}.gz" not in known, file
    until(lambda: any(file in name for name in copies(STORE, "log.")), "the entry to be in the store", 150, 0.2)
    took = time.monotonic() - started
    running.stop()
    return f"what was written after the start is in the store {took:.0f} s later"


# --- somebody hears of it ---------------------------------------------------------------
@check("the monitoring runs, and a full disk is noticed")
def _():
    global watch, keeper
    lab.atexit.register(run, "docker", "start", gitea.name, ok=False)
    (SMALL / "store").mkdir()
    keeper = backup(store=SMALL / "store", data=SMALL / "work", label="-full", metrics=f"127.0.0.1:{FIGURES + 4}").start()
    watch = Monitoring(types.SimpleNamespace(data=WORK), database.host)
    watch.start()
    full = Fault(watch, "there is hardly any room on both disks", "RoomLow place=disk of this computer", "RoomLow place=disk of the recovery store", repair=keeper.stop)
    said = full.fires(200)
    keeper.stop()

    # Everything as it should be. The process runs for the first time in a while, but the copies are new.
    keeper = backup(metrics=f"127.0.0.1:{FIGURES + 4}").start()
    return f"{said}, {full.ends()}"


@check("the database cannot put a file into its folder: the figure says since when")
def _():
    wal = database.recovery / "wal"
    wal.chmod(0o500)
    try:
        link.execute("INSERT INTO captured VALUES (-1)")
        until(lambda: time.time() - figure("sanad_backup_log_until_timestamp_seconds", place="database") > 60, "the figure to fall behind", 200, 1)
        waits = int(link.execute("SELECT count(*) FROM pg_ls_archive_statusdir() WHERE name LIKE '%.ready'").fetchone()[0])
        assert waits >= 1, waits
    finally:
        wal.chmod(0o700)
    until(lambda: time.time() - figure("sanad_backup_log_until_timestamp_seconds", place="database") < 60, "the figure to catch up", 200, 1)
    until(lambda: time.time() - figure("sanad_backup_log_until_timestamp_seconds", place="store") < 15, "the log to be in the store", 60, 1)


def older(name, seconds):
    """Gives a copy the name that it would have if it had been made earlier."""
    parts = name.split(".")
    at = next(i for i, part in enumerate(parts) if part.endswith("Z"))
    parts[at] = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime(time.time() - seconds))
    (STORE / "backups" / name).rename(STORE / "backups" / ".".join(parts))


@check("the store is away, the copies are too old, and a file of the log has gone: somebody hears of each")
def _():
    global keeper
    keeper.stop()
    for kind in ("base.", "forge."):
        for age, name in enumerate(reversed(copies(STORE, kind))):
            older(name, 27 * 3600 + age)
    log = copies(STORE, "log.")
    (STORE / "backups" / log[-2]).unlink()
    (database.recovery / "wal" / log[-2].split(".", 2)[2]).unlink(missing_ok=True)

    def repair():
        """The containers have their old names again, and the store is back."""
        global keeper
        (WORK / "away").rename(STORE)
        keeper.stop()
        keeper = backup(metrics=f"127.0.0.1:{FIGURES + 4}").start()
    # A container that is not there cannot be copied.
    keeper = backup(label="-blind", database_container="sanad-nobody", forge_container="sanad-nobody", metrics=f"127.0.0.1:{FIGURES + 4}").start()
    many = Fault(watch, "no copy can be made", "LogGap", "CopyMissing copy=journal", "CopyMissing copy=forge", "JournalCopyLate place=database", "JournalCopyLate place=store", repair=repair)
    until(lambda: figure("sanad_backup_log_files_missing") == 1, "the gap to be found", 30, 0.5)
    STORE.rename(WORK / "away")
    link.execute("INSERT INTO captured VALUES (-2)")
    said = many.fires(480)
    ended = many.ends()
    assert figure("sanad_backup_log_files_missing") == 0, "the gap is still there"
    assert len(copies(STORE, "base.")) >= 2, "no new copy of the database was made after the gap"
    return f"{said}, {ended}"


@check("the process has ended: somebody is told once")
def _():
    keeper.stop()
    ended = Fault(watch, "the backup process has ended", "ProcessDown process=backup", quiet=["FiguresMissing figures=of the copies"], repair=keeper.start)
    return f"{ended.fires(220)}, {ended.ends()}"


@check("the process needs little, and never wrote a secret into its log")
def _():
    time.sleep(60)
    status = pathlib.Path(f"/proc/{keeper.process.pid}/status").read_text()
    memory = int(status.split("VmRSS:")[1].split()[0]) / 1024
    used = sum(int(n) for n in pathlib.Path(f"/proc/{keeper.process.pid}/stat").read_text().rsplit(")", 1)[1].split()[11:15]) / os.sysconf("SC_CLK_TCK")
    since = time.time() - (pathlib.Path(f"/proc/{keeper.process.pid}").stat().st_mtime)
    logs = "".join(f.read_text() for f in evidence("x").parent.glob("backup*.log"))
    assert PASSWORD.read_text() not in logs
    watch.save()
    assert memory < 60, memory
    return f"{memory:.0f} MB, and {used / since:.3f} of a processor core"


if __name__ == "__main__":
    main()
