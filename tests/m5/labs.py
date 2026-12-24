#!/usr/bin/env python3
"""Puts the lab aside for an exercise in a second one, and brings it back.

    tests/m5/labs.py aside       # stop everything and delete the cluster, about a minute
    tests/m5/labs.py back        # a new cluster, the services, the platform and the tenants, about ten minutes

Both labs need the same ports, the same names for the containers and the same name for the cluster. So
only one of them can run, as docs/runbooks/start-and-stop.md says. Nothing that a lab has stored is deleted.
"""
import datetime
import json
import os
import pathlib
import signal
import subprocess
import sys
import time

os.environ.setdefault("TEST_API", "127.0.0.1:8081")                 # the lab's own
sys.path[1:1] = [str(pathlib.Path(__file__).resolve().parents[1] / f) for f in ("m4", "m2", "m0")]

import lab                                                          # noqa: E402  first: it makes the helpers of M0 importable
from lib import CONTEXT, ROOT, evidence, objects, run, until        # noqa: E402

PROGRAMS = {"platform-api", "git-worker", "merge-service", "status-observer"}
TENANTS = ("team-alpha", "team-beta")


def pids(pattern):
    """The process numbers only. A command line can hold an address with a token."""
    return [int(pid) for pid in run("pgrep", "-f", pattern, ok=False).stdout.split()]


class Lab:
    """A folder with the project, in which somebody types the commands of the documents."""

    def __init__(self, folder, *words, **names):
        """words are written behind every make, and names count in its environment."""
        self.folder, self.words, self.names, self.process, self.typed = pathlib.Path(folder), words, names, None, []

    def type(self, *words, ok=True, timeout=1800, **names):
        """Types one command. The evidence keeps it with its output and its time."""
        began, clock = datetime.datetime.now(datetime.timezone.utc), time.monotonic()
        out = subprocess.run([str(w) for w in words], cwd=self.folder, capture_output=True, text=True, timeout=timeout, env={**os.environ, **self.names, **names})
        seconds = time.monotonic() - clock
        self.typed.append((" ".join(str(w) for w in words), seconds))
        with open(evidence("commands.txt"), "a") as log:
            log.write(f"$ {' '.join(str(w) for w in words)}      # {began:%H:%M:%S} UTC, {seconds:.0f} s, exit code {out.returncode}\n{out.stdout}{out.stderr}\n")
        assert out.returncode == 0 or not ok, f"{' '.join(str(w) for w in words)[:100]}: {(out.stdout + out.stderr).strip()[-600:]}"
        return out.stdout + out.stderr

    def make(self, *targets, ok=True, timeout=1800, **names):
        """names are written behind the targets, as the documents do it."""
        return self.type("make", *targets, *(f"{k}={v}" for k, v in names.items()), *self.words, ok=ok, timeout=timeout)

    def start(self, log=None, **names):
        """make platform, in a window of its own. It ends with stop() or with the exercise."""
        assert not pids("^lab/bin/"), "another platform is running"
        self.process = subprocess.Popen(["make", "platform", *(f"{k}={v}" for k, v in names.items()), *self.words], cwd=self.folder, stdin=subprocess.DEVNULL,
                                        stdout=open(log or evidence("platform.txt"), "a"), stderr=subprocess.STDOUT, start_new_session=True, env={**os.environ, **self.names})

        def ready():
            assert self.process.poll() is None, "make platform has ended"
            return lab.call("GET", "/readyz")[0] == 200 and {pathlib.Path(f"/proc/{p}/cmdline").read_bytes().split(b"\0")[0].decode().rsplit("/", 1)[1] for p in pids("^lab/bin/")} >= PROGRAMS
        until(ready, "make platform", 300, 0.2)

    def stop(self):
        """Ctrl-C in that window."""
        if self.process and self.process.poll() is None:
            os.killpg(self.process.pid, signal.SIGINT)
            self.process.wait(60)
        until(lambda: not pids("^lab/bin/"), "the end of the platform", 60, 0.2)

    def commit(self):
        return self.type("git", "rev-parse", "HEAD").strip()


def home():
    """The lab that everybody uses. Its containers were made in the first folder of the repository, and in
    another one make would replace them."""
    first = pathlib.Path(run("git", "rev-parse", "--path-format=absolute", "--git-common-dir")).parent
    if first == ROOT:
        return Lab(ROOT)
    return Lab(ROOT, f"SERVICES=LAB_UID={os.getuid()} LAB_GID={os.getgid()} docker compose --project-directory {first}/deploy/local -f deploy/local/compose.yaml")


def kill():
    """The platform is gone in one moment, without any chance to put something in order."""
    gone = datetime.datetime.now(datetime.timezone.utc)
    for pid in pids("^bash scripts/platform.sh") + pids("^lab/bin/"):
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
    until(lambda: not pids("^lab/bin/"), "the end of the platform", 10, 0.1)
    return gone


def aside():
    """Stops the lab as for the night, and deletes its cluster."""
    for pid in pids("^bash scripts/platform.sh")[:1]:
        os.kill(pid, signal.SIGTERM)
    until(lambda: not pids("^lab/bin/"), "the end of the platform", 60, 0.2)
    lab = home()
    for what in ("monitoring-stop", "services-stop", "down"):
        lab.make(what)


def ready(*wanted):
    """Whether these apps are Ready in the cluster, as (namespace, app)."""
    found = {(a["metadata"]["namespace"], a["metadata"]["name"]): {c["type"]: c["status"] for c in a.get("status", {}).get("conditions", [])}.get("Ready") for a in objects("applications.sanad.internal", "-A")}
    missing = {w: found.get(w) for w in wanted if found.get(w) != "True"}
    assert not missing, missing
    return True


def back():
    """What start-and-stop.md says for after the computer was off. The platform goes on when this has ended."""
    lab = home()
    for what in ("lab", "services", "controller"):
        lab.make(what)
    log = ROOT / "lab" / "m5" / "platform.txt"
    log.parent.mkdir(parents=True, exist_ok=True)
    lab.start(log=log)
    for name in TENANTS:
        lab.make("tenant", FILE=f"deploy/local/{name}.yaml")
    lab.make("monitoring")
    until(lambda: ready(("team-alpha", "web"), ("team-beta", "shop")), "the apps", 600, 2)
    return lab


def cluster():
    """The number that Kubernetes gave this cluster. Every new one has another."""
    return json.loads(run("kubectl", "--context", CONTEXT, "get", "namespace", "kube-system", "-o", "json"))["metadata"]["uid"]


if __name__ == "__main__":
    if sys.argv[1:] not in (["aside"], ["back"]):
        sys.exit(__doc__)
    {"aside": aside, "back": back}[sys.argv[1]]()
