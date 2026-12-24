#!/usr/bin/env python3
"""M0-11: journal capture and restore.

    lab/venv/bin/python -B tests/m0/m0_11_journal_capture.py [--minutes 10] [--store USER@HOST]

Three PostgreSQL servers run side by side, each with its own data and its own recovery
folder. They have the image and the settings of deploy/local/compose.yaml. Each one gets
one row a second for ten minutes and is then killed. A new server is built from the recovery
folder alone. The rows are numbered, so the loss does not depend on any clock.

The three are killed at different moments between two archived files: shortly before the
next one, when most is lost, in the middle, and shortly after one.

With --store, a job looks every ten seconds and brings every finished file to that computer.
The restore then uses only what had arrived there when the server was killed, as if this
computer were gone.

The other checks have servers of their own and run at the same time. They kill a server
around one copy into the archive, and restore from an archive with a damaged file.
"""
import argparse
import concurrent.futures
import contextlib
import datetime
import gzip
import json
import re
import shutil
import sys
import threading
import time

import psycopg
import yaml

from journal import EPOCH
from lib import ROOT, check, evidence, main, run, secret, until
from store import Store, pipe
from test_schema import migrate

options = argparse.ArgumentParser()
options.add_argument("--minutes", type=float, default=10)
options.add_argument("--store")
options = options.parse_args()
MINUTES = options.minutes
sys.argv[1:] = []                                                   # lib.main takes no arguments

RUN = datetime.datetime.now(datetime.timezone.utc).strftime("%m%d%H%M%S")
STORE = Store(options.store, f"m0-11-{RUN}") if options.store else None
SERVICE = yaml.safe_load((ROOT / "deploy" / "local" / "compose.yaml").read_text())["services"]["database"]
SETTINGS = [word.replace("$$", "$") for word in SERVICE["command"]]                  # Compose writes $ as $$
WORK = ROOT / "lab" / "m0" / "capture" / RUN
PHASES = {"1": ("shortly before the next file", 57), "2": ("in the middle", 30), "3": ("shortly after a file", 3)}
made, runs = [], {}
pool, jobs = concurrent.futures.ThreadPoolExecutor(12), {}


def meanwhile(name):
    """A check that runs beside the others. The setup starts it, and its turn waits for the result."""
    def wrap(fn):
        jobs[name] = fn
        check(name)(lambda: jobs[name].result())
        return fn
    return wrap


@check("setup: the parts have started, each with servers of its own")
def _():
    for name, fn in jobs.items():
        jobs[name] = pool.submit(fn)
    return f"{len(jobs)} parts"


def docker(*words, **more):
    return run("docker", *words, **more)


class Server:
    """One PostgreSQL server with the lab's settings and its own recovery folder."""

    def __init__(self, name, recovery, first=(), *mounts):
        self.name, self.recovery, self.volume = f"sanad-m011-{RUN}-{name}", recovery, f"sanad-m011-{RUN}-{name}"
        (recovery / "wal").mkdir(parents=True, exist_ok=True)
        docker("volume", "create", self.volume)
        made.append(self)
        if first:
            self.tool(*first)
        docker("run", "-d", "--name", self.name, *self.common(), "--publish", "127.0.0.1::5432", "--env", "POSTGRES_DB=platform",
               "--env", "POSTGRES_PASSWORD_FILE=/run/secrets/database", "--volume", f"{ROOT}/lab/secrets/database:/run/secrets/database:ro",
               *[word for mount in mounts for word in ("--volume", mount)], SERVICE["image"], *SETTINGS)
        self.link = None

    def common(self):
        me = run("id", "-u") + ":" + run("id", "-g")
        return ["--memory", "256m", "--memory-swap", "256m", "--user", me, "--volume", f"{self.volume}:/var/lib/postgresql", "--volume", f"{self.recovery}:/recovery"]

    def tool(self, *words):
        """Runs a command on this server's data folder while no server uses it."""
        return docker("run", "--rm", *self.common(), "--entrypoint", "", SERVICE["image"], *words)

    def connect(self):
        port = docker("port", self.name, "5432").splitlines()[0].rsplit(":", 1)[1]
        return psycopg.connect(f"postgresql://postgres:{secret('database')}@127.0.0.1:{port}/platform", autocommit=True, connect_timeout=5)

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
        self.link = self.connect()

    def sql(self, text, *args):
        found = self.link.execute(text, args)
        return found.fetchall() if found.description else []

    def kill(self):
        """The first process of the container is the server. Killing it ends every other one at once."""
        docker("kill", "--signal", "KILL", self.name)

    def base_backup(self):
        docker("exec", self.name, "pg_basebackup", "-U", "postgres", "-D", "/recovery/base/1", "--checkpoint=fast")

    def files(self):
        return finished(self.recovery)

    def archived(self):
        return [f.name.removesuffix(".gz") for f in self.files()]

    def archiver(self):
        return dict(zip(("archived", "failed", "last"), self.sql("SELECT archived_count, failed_count, last_archived_wal FROM pg_stat_archiver")[0]))

    def log(self):
        return docker("logs", self.name, ok=False).stderr


def finished(recovery):
    """The finished files of the log, oldest first. The others belong to base backups and restores."""
    return sorted(f for f in (recovery / "wal").iterdir() if len(f.name.removesuffix(".gz")) == 24)


RESTORE = re.search(r"^restore_command = '.*'$", (ROOT / "docs" / "internals.md").read_text(), re.M)[0]


def gaps(names):
    """The files that are missing between the first and the last one. A file holds 16 MB, so 256 of them fill one of the middle numbers."""
    numbers = [int(name[8:16], 16) * 256 + int(name[16:], 16) for name in names]
    return [f"{names[0][:8]}{n // 256:08X}{n % 256:08X}" for n in range(numbers[0], numbers[-1]) if n not in numbers]


def restored(name, recovery):
    """Backup of the journal in docs/internals.md: a new server from the base backup and the archive. Returns it with the seconds that it took."""
    started = time.monotonic()
    script = f"""set -e
        cp -a /recovery/base/1 "$PGDATA"
        cat >>"$PGDATA/postgresql.auto.conf" <<'END'
{RESTORE}
END
        touch "$PGDATA/recovery.signal"
        """
    server = Server(name, recovery, ("sh", "-c", 'mkdir -p "$(dirname "$PGDATA")"\n' + script))
    try:
        server.ready(120)
    except AssertionError:
        last = [line for line in server.log().splitlines() if "FATAL" in line and "starting up" not in line]
        raise AssertionError("the new server does not start: " + (last[-1] if last else server.log()[-300:])) from None
    return server, time.monotonic() - started


class Writer(threading.Thread):
    """Writes one numbered row a second, and remembers when the server confirmed each one."""

    def __init__(self, server):
        super().__init__(daemon=True)
        self.link, self.confirmed, self.sent, self.problem, self.stopping = server.connect(), {}, 0, None, threading.Event()
        self.link.execute("CREATE TABLE IF NOT EXISTS captured (n bigint PRIMARY KEY, written timestamptz NOT NULL DEFAULT clock_timestamp())")
        self.start()

    def run(self):
        begin = time.monotonic()
        while not self.stopping.wait(max(0.0, begin + self.sent - time.monotonic())):
            self.sent += 1
            try:
                self.link.execute("INSERT INTO captured (n) VALUES (%s)", [self.sent])
            except psycopg.Error as exc:
                self.problem = exc
                return
            self.confirmed[self.sent] = time.monotonic()


class Carrier(threading.Thread):
    """Brings the files of one recovery folder to the store. It looks for new ones every ten seconds."""

    def __init__(self, recovery):
        super().__init__(daemon=True)
        self.recovery, self.arrived, self.took, self.failed, self.stopping = recovery, {}, [], 0, threading.Event()

    def bring(self, *names):
        """A file gets its name there only when it is complete, as in the archive command."""
        there, started = self.recovery.name, time.monotonic()
        pipe(["tar", "-C", str(self.recovery), "-cf", "-", *names],
             STORE.command(f"mkdir -p {there}/part {there}/base {there}/wal && cd {there} && tar -C part -xf - && sync && "
                           f"mv part/{names[0].split('/')[0]}/* {names[0].split('/')[0]}/"))
        self.took.append(time.monotonic() - started)
        self.arrived.update(dict.fromkeys(names, time.monotonic()))

    def run(self):
        while not self.stopping.wait(10):
            new = [name for name in (f"wal/{f.name}" for f in finished(self.recovery)) if name not in self.arrived]
            try:
                if new:
                    self.bring(*new)
            except AssertionError:                                      # the next look tries again
                self.failed += 1

    def fetch(self, killed):
        """A new recovery folder with what had arrived at that moment."""
        self.stopping.set()
        self.join()
        target = self.recovery.with_name(f"{self.recovery.name}-fetched")
        target.mkdir()
        pipe(STORE.command(f"cd {self.recovery.name} && COPYFILE_DISABLE=1 tar --format ustar -cf - " + " ".join(n for n, at in self.arrived.items() if at <= killed)),
             ["tar", "-C", str(target), "-xf", "-"])
        return target


def structure(server):
    """Everything about the journal except its rows. pg_dump marks each dump with a random word."""
    text = docker("exec", server.name, "pg_dump", "-U", "postgres", "--schema-only", "platform")
    return [line for line in text.splitlines() if not line.startswith(("\\restrict", "\\unrestrict"))]


# --- ten minutes, then the loss of the server -----------------------------------
def one_run(number):
    where, second = PHASES[number]
    recovery = WORK / number
    server = Server(number, recovery)
    server.ready()
    migrate(server.link)
    server.sql("INSERT INTO platform.platform_state (recovery_epoch, ledger_commit, write_mode) VALUES (%s, 'none', 'open')", EPOCH)
    writer, begin = Writer(server), time.monotonic()
    time.sleep(5)
    server.base_backup()                                            # early, so that the restore has to replay nearly everything
    carrier = Carrier(recovery) if STORE else None
    if carrier:
        carrier.bring("base/1")
        carrier.start()
    time.sleep(max(0.0, begin + 60 * MINUTES - time.monotonic()))
    before = structure(server)

    # The next file follows about 60 seconds after the last one.
    last = server.archiver()["last"]
    until(lambda: server.archiver()["last"] != last, "the next archived file", 90, 0.05)
    time.sleep(second)
    counted, killed = server.archiver(), time.monotonic()
    server.kill()
    writer.join(10)
    assert writer.problem and not writer.is_alive(), "the writer noticed nothing"
    confirmed = {n: at for n, at in writer.confirmed.items() if at < killed}
    started = time.monotonic()
    if carrier:
        recovery = carrier.fetch(killed)
    fetched = time.monotonic() - started
    files = finished(recovery)
    assert not gaps([f.name.removesuffix(".gz") for f in files]), files

    new, took = restored(f"{number}-new", recovery)
    rows = [n for (n,) in new.sql("SELECT n FROM captured ORDER BY n")]
    lost = [n for n in confirmed if n not in set(rows)]
    result = {
        "killed": where, "rows confirmed": len(confirmed), "minutes": round((killed - begin) / 60, 2), "rows restored": len(rows), "rows lost": len(lost),
        "seconds lost": round(killed - confirmed[min(lost)], 1) if lost else 0, "restore seconds": round(fetched + took, 1),
        "archived files": counted["archived"], "failed copies": counted["failed"], "KB for all of them": round(sum(f.stat().st_size for f in files) / 1000),
        "KB for the last minute": round(files[-1].stat().st_size / 1000)}
    if carrier:
        result |= {"files that had reached the store": len(files), "failed copies to the store": carrier.failed,
                   "slowest copy of new files": round(max(carrier.took[1:], default=0), 1), "seconds to fetch them": round(fetched, 1)}
    runs[number] = result
    assert rows == list(range(1, len(rows) + 1)), "rows are missing in the middle"
    assert structure(new) == before, "the restored journal has other tables, functions or rights"
    assert new.sql("SELECT recovery_epoch FROM platform.platform_state") == [(EPOCH,)]
    # It is a working server: it takes a row, and its own archive goes on beside the old files.
    new.sql("INSERT INTO captured (n) VALUES (%s)", len(rows) + 1)
    new.sql("SELECT pg_switch_wal()")
    until(lambda: new.archiver()["last"] and new.archiver()["last"].startswith("00000002"), "the new server to archive as well", 30, 0.2)
    assert new.archiver()["failed"] == 0, new.archiver()


@meanwhile(f"three servers take one row a second for {MINUTES:g} minutes, are killed, and are restored from "
           + ("what had reached the store" if STORE else "the recovery folder"))
def _():
    problems = {}

    def guarded(number):
        try:
            one_run(number)
        except Exception as exc:
            problems[number] = f"{type(exc).__name__}: {exc}"
    threads = [threading.Thread(target=guarded, args=(n,)) for n in PHASES]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    evidence("runs.json").write_text(json.dumps(runs, indent=1) + "\n")
    for number, result in sorted(runs.items()):
        print(f"      run {number}: " + ", ".join(f"{k} {v}" for k, v in result.items()), flush=True)
    assert not problems and len(runs) == 3, problems
    return "every restored row is in order, and tables, functions and rights are the same"


@check("no run loses more than two minutes of rows")
def _():
    assert len(runs) == 3 and all(r["minutes"] >= MINUTES for r in runs.values())
    worst = max(r["seconds lost"] for r in runs.values())
    assert worst <= 120, runs
    return "lost: " + ", ".join(f"{r['seconds lost']} s" for _, r in sorted(runs.items()))


@check("the restore time is recorded")
def _():
    assert all(r["restore seconds"] > 0 for r in runs.values())
    return ", ".join(f"{r['restore seconds']} s" for _, r in sorted(runs.items()))


# --- a crash around one copy ------------------------------------------------------
def with_slow_copy(name):
    """A server whose copy into the archive stops halfway while the file /recovery/hold exists.

    Whatever program the archive command copies with, a stand-in in front of it writes half
    of the output and waits. Killing the server then leaves what a real crash leaves.
    """
    recovery, stand_in = WORK / name, WORK / f"{name}-stand-in"
    stand_in.mkdir(parents=True)
    (stand_in / "gzip").write_text("""#!/bin/sh
[ -e /recovery/hold ] || exec /usr/bin/gzip "$@"
/usr/bin/gzip "$@" >/tmp/whole
head -c $(($(stat -c %s /tmp/whole) / 2)) /tmp/whole
touch /recovery/halfway; exec sleep 600
""")
    (stand_in / "cp").write_text("""#!/bin/sh
[ -e /recovery/hold ] || exec /usr/bin/cp "$@"
head -c 8000000 "$1" >"$2"
touch /recovery/halfway; exec sleep 600
""")
    for file in stand_in.iterdir():
        file.chmod(0o755)
    server = Server(name, recovery, (), *[f"{file}:/usr/local/sbin/{file.name}:ro" for file in stand_in.iterdir()])
    server.ready()
    return server


@meanwhile("a crash in the middle of a copy: the archive can still be restored, and archiving goes on after the restart")
def _():
    server = with_slow_copy("copy")
    server.sql("CREATE TABLE captured (n bigint PRIMARY KEY)")
    server.base_backup()
    server.sql("INSERT INTO captured VALUES (1)")
    server.sql("SELECT pg_switch_wal()")
    until(lambda: server.archiver()["archived"] >= 1 and server.archiver()["last"] in server.archived(), "the first file", 30, 0.1)
    whole = until(lambda: server.sql("SELECT pg_walfile_name(pg_current_wal_lsn())")[0][0], "the next file's name")
    (server.recovery / "hold").touch()
    server.sql("INSERT INTO captured VALUES (2)")
    server.sql("SELECT pg_switch_wal()")
    until((server.recovery / "halfway").exists, "the copy to be halfway", 30, 0.05)
    server.kill()
    left = {f.name: f.stat().st_size for f in (server.recovery / "wal").iterdir() if f.name.startswith(whole)}
    (server.recovery / "hold").unlink()
    problems = []

    keep = WORK / "copy-restored"                                   # the restore must not touch what the old server goes on with
    shutil.copytree(server.recovery, keep)
    try:
        new, _ = restored("copy-new", keep)
        rows = new.sql("SELECT n FROM captured ORDER BY n")
        if rows != [(1,)]:
            problems.append(f"the restored server has the rows {rows}")
    except AssertionError as exc:
        problems.append(str(exc))

    docker("start", server.name)
    server.ready()
    try:
        until(lambda: whole in server.archived() and server.archiver()["last"] >= whole, "the cut file to be archived after the restart", 15, 0.2)
    except AssertionError:
        problems.append(f"after the restart nothing is archived any more: {server.archiver()}")
    assert not problems, f"the crash left {left}. " + " And ".join(problems)
    return f"the crash left {left}"


@meanwhile("a crash after the copy, before the server noted it: the same file is accepted again")
def _():
    server = with_slow_copy("noted")
    server.sql("CREATE TABLE captured (n bigint PRIMARY KEY)")
    server.sql("SELECT pg_switch_wal()")
    done = until(lambda: server.archiver()["last"], "the first file", 30, 0.1)
    server.kill()
    # The server keeps a note for each file. This is the note as it was a moment before the copy.
    server.tool("sh", "-c", f'cd "$PGDATA/pg_wal/archive_status" && if [ -e {done}.done ]; then mv {done}.done {done}.ready; else touch {done}.ready; fi && ls')
    docker("start", server.name)
    server.ready()
    server.sql("INSERT INTO captured VALUES (1)")
    server.sql("SELECT pg_switch_wal()")
    try:
        until(lambda: (server.archiver()["last"] or "") > done, "the file after it", 15, 0.2)
    except AssertionError:
        raise AssertionError(f"after the restart nothing is archived any more: {server.archiver()}") from None
    return f"failed copies: {server.archiver()['failed']}"


@meanwhile("a file that another server archived under the same name is never replaced")
def _():
    server = with_slow_copy("foreign")
    server.sql("SELECT pg_switch_wal()")
    first = until(server.files, "the first file", 30, 0.1)[0]
    name = server.sql("SELECT pg_walfile_name(pg_current_wal_lsn())")[0][0]
    foreign = first.with_name(name + first.suffix)
    foreign.write_bytes(gzip.compress(b"another server's work") if first.suffix else b"another server's work")
    before = foreign.read_bytes()
    server.sql("CREATE TABLE captured (n bigint PRIMARY KEY)")
    server.sql("SELECT pg_switch_wal()")
    until(lambda: server.archiver()["failed"] >= 1, "the server to report the conflict", 30, 0.2)
    assert foreign.read_bytes() == before, "the file was replaced"
    return "the server reports a failed copy instead"


# --- a bad archive -----------------------------------------------------------------
@meanwhile("a damaged file stops the restore, and a missing one shows as a gap in the names")
def _():
    server = Server("bad", WORK / "bad")
    server.ready()
    server.sql("CREATE TABLE captured (n bigint PRIMARY KEY)")
    server.base_backup()
    for n in (1, 2, 3):
        server.sql("INSERT INTO captured VALUES (%s)", n)
        name = server.sql("SELECT pg_walfile_name(pg_switch_wal())")[0][0]
        until(lambda: name in server.archived(), "the file", 30, 0.1)
    server.kill()
    last_but_one = server.files()[-2]
    whole = last_but_one.read_bytes()

    def rows(name):
        keep = WORK / name
        shutil.copytree(server.recovery, keep)
        return [n for (n,) in restored(name, keep)[0].sql("SELECT n FROM captured ORDER BY n")]
    assert rows("bad-none") == [1, 2, 3] and not gaps(server.archived())
    last_but_one.write_bytes(whole[:len(whole) // 2])
    try:
        found = rows("bad-damaged")
    except AssertionError as exc:
        said = str(exc)
        assert last_but_one.name.removesuffix(".gz") in said, said
    else:
        raise AssertionError(f"the restore ended without an error and has only the rows {found}")
    last_but_one.unlink()
    found, missing = rows("bad-missing"), gaps(server.archived())
    assert missing == [last_but_one.name.removesuffix(".gz")], missing
    return f"damaged: {said.split('FATAL:')[-1].strip()}; missing: the new server starts, but only with the rows {found}"


@check("cleanup: every server and volume of this run is gone")
def _():
    concurrent.futures.wait([job for job in jobs.values()])
    with open(evidence("servers.log"), "w") as log:
        for server in made:
            log.write(f"=== {server.name}\n{server.log()}\n")
            docker("rm", "--force", server.name)
            docker("volume", "rm", server.volume)
    shutil.rmtree(WORK)
    if STORE:
        STORE.run(f"cd .. && rm -r m0-11-{RUN}")
    assert not docker("ps", "-aq", "--filter", f"name=sanad-m011-{RUN}")
    return f"{len(made)} servers"


if __name__ == "__main__":
    with STORE.awake() if STORE else contextlib.nullcontext():
        main()
