"""What the scripts of M5 share: the lab's own platform, a client in the cluster that asks at fixed
times, and files with one line for each attempt.

The measurements use the platform that `make platform` has started, with everything around it: the
monitoring, the backups, and the recovery store on another computer. team-alpha has the measured
apps. The five other apps are in team-beta, and nobody touches them meanwhile.
"""
import atexit
import collections
import concurrent.futures
import csv
import datetime
import hashlib
import itertools
import json
import os
import pathlib
import re
import subprocess
import sys
import threading
import time
import urllib.request

os.environ.setdefault("TEST_API", "127.0.0.1:8081")                 # the lab's own API
sys.path[1:1] = [str(pathlib.Path(__file__).resolve().parents[1] / "m3")]

from common import lab, m1                                          # noqa: E402  first: it makes the helpers of M0 importable
import figures                                                      # noqa: E402
import forge                                                        # noqa: E402
import psycopg                                                      # noqa: E402
import signing                                                      # noqa: E402
from lib import ROOT, evidence, kubectl, objects, run, secret, until  # noqa: E402

FIXTURE, OTHERS = "localhost:5001/approved/fixture", ("shop", "still-1", "still-2", "still-3", "still-4")
WORKERS = ("sanad-worker", "sanad-worker2", "sanad-worker3")
SMALL = {"requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"cpu": "100m", "memory": "32Mi"}}
# The spec of contracts/fixtures/a-first.yaml, which the protocol names.
MEASURED = {"requests": {"cpu": "100m", "memory": "128Mi"}, "limits": {"cpu": "500m", "memory": "256Mi"}}


def journal(question, *values):
    with psycopg.connect(f"postgresql://postgres:{secret('database')}@127.0.0.1:5432/platform", autocommit=True, connect_timeout=5) as db:
        found = db.execute(question, values)
        return found.fetchall() if found.description else []


def spec(image, replicas=3, resources=None, **config):
    return {**lab.wanted(image, replicas, **config), "resources": resources or MEASURED}


# --- people and tenants --------------------------------------------------------------------
class Person(lab.Person):
    """Somebody whose token is renewed in the background, so no measured request waits for a sign-in."""

    def __init__(self, name):
        super().__init__(name)
        self.token()
        threading.Thread(target=self.renew, daemon=True).start()

    def renew(self):
        while True:
            time.sleep(max(1, self.until - time.monotonic() - 60))
            try:
                found = lab.tokens(self.name)
                self.access, self.until = found["access_token"], time.monotonic() + found["expires_in"] - 60
            except Exception as error:                              # the old one still counts for two minutes
                print(f"{self.name} could not sign in again: {error!r}", file=sys.stderr)
                time.sleep(5)


class Team(lab.Tenant):
    """A tenant of the lab. Unlike the tenants of a test, it stays."""

    def __init__(self, name, developer, maintainers):
        [(repository,)] = journal("SELECT repository FROM platform.tenants WHERE name = %s", name)
        self.name, self.forge = name, forge.Tenant.known(name, repository)
        self.developer, self.maintainer, self.remover = Person(developer), maintainers[0], lab.Person(maintainers[-1])

    def approve(self, operation):
        """A maintainer approves the proposal. The time that this takes is no part of a measurement."""
        number = int(self.reach(operation, "AwaitingApproval")["reviewUrl"].rsplit("/", 1)[1])
        until(lambda: self.forge.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.1)
        forge.must(self.forge.review(self.maintainer, number))

    def request(self, app, wanted):
        """Asks for a new app, or for a change of one that is there. Returns the operation. Whatever an attempt that
        failed has left open is ended first, because it is counted already and would have this one refused."""
        self.take_back(app)
        found, answer = self.developer.call("GET", self.path(app))
        if found == 404 or answer["lifecycleState"] == "archived":
            return self.accepted(self.path(), {"name": app, "spec": wanted})
        return self.accepted(self.path(app, "changes"), {"baseRelease": answer["desiredRelease"], "spec": wanted})

    def decommission(self, app):
        self.take_back(app)
        return super().decommission(app)

    def release(self, app, wanted):
        """The whole way from a request to Ready."""
        operation = self.request(app, wanted)
        self.approve(operation)
        self.reach(operation, "Ready", timeout=300)
        return operation

    def has(self, app, wanted):
        """Makes sure that the app runs with this spec."""
        found, answer = self.developer.call("GET", self.path(app))
        if found == 200 and answer["health"]["status"] == "Ready":
            now = answer["spec"]
            if all(now[k] == v for k, v in wanted.items() if k != "disruption"):
                return
        self.release(app, wanted)

    def close(self, operation, comment="Only a measurement", who=None):
        status, answer = (who or self.developer).call("POST", f"/v1/operations/{operation}/close", {"comment": comment})
        assert status in (200, 202), (status, answer)
        return answer

    def take_back(self, app, note=lambda **row: print("      take back:", json.dumps(row), flush=True)):
        """A maintainer ends whatever is open for this app, and repeats that until nothing is. An open request keeps its app
        reserved, so one that stays has every later one refused. The journal says what is open, because the answer with the
        number can be lost. note hears of every attempt."""
        for attempt in itertools.count(1):
            operation = state = problem = ""
            try:
                there = journal("""SELECT o.id::text FROM platform.operations o JOIN platform.tenants t ON t.id = o.tenant_id
                                   WHERE t.name = %s AND o.app_name = %s AND o.closed_at IS NULL""", self.name, app)
                if not there:
                    return
                [(operation,)] = there
                answer = self.close(operation, who=self.remover)
                state = answer["state"]
                if answer["final"]:
                    return
            except Exception as error:
                problem = repr(error)[:300]
            finally:
                if operation or problem:
                    note(operation=operation, attempt=attempt, state=state, problem=problem)
            time.sleep(min(attempt, 10))

    def endings(self, since, *apps):
        """How the requests for these apps have ended since then, as the journal says: {state: how many}."""
        return dict(journal("""SELECT o.state, count(*) FROM platform.operations o JOIN platform.tenants t ON t.id = o.tenant_id
                               WHERE t.name = %s AND o.app_name = ANY(%s) AND o.created_at >= %s GROUP BY o.state""", self.name, list(apps), since))


def teams():
    found = Team("team-alpha", "dana", ("mona", "rita")), Team("team-beta", "omar", ("rita", "lina"))
    for team in found:                                              # a run that was cut off can have left something
        for (app,) in journal("SELECT o.app_name FROM platform.operations o JOIN platform.tenants t ON t.id = o.tenant_id WHERE t.name = %s AND o.closed_at IS NULL", team.name):
            team.take_back(app)
    return found


# --- images --------------------------------------------------------------------
def image(name, version, source="cmd/fixture-service/main.go"):
    """An image with a layer of its own. The programs are the same as in the test service, and only the
    number of the build differs. So a worker that has one of them does not have a part of another."""
    folder, tag = ROOT / "lab" / "m5" / "images" / name, f"localhost:5001/approved/bench:{name}"
    folder.mkdir(parents=True, exist_ok=True)
    run("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", f"-s -w -X main.version={version} -buildid={name}", "-o", folder / "fixture-service", ROOT / source, CGO_ENABLED="0", GOOS="linux", GOARCH="amd64")
    run("docker", "build", "-q", "--provenance=false", "-f", ROOT / "cmd" / "fixture-service" / "Dockerfile", "--output", f"type=image,name={tag},rewrite-timestamp=true", folder, SOURCE_DATE_EPOCH="0")
    return signing.publish(tag)


def images():
    """Everything that M5 runs: the two versions of the test service, the same two for plain Kubernetes, one for
    the apps that nobody touches, and the client."""
    run("make", "-s", "fixture")
    found = {v: signing.publish(f"{FIXTURE}:{v}") for v in ("a", "b")}
    found |= {f"native-{v}": image(f"native-{v}", v) for v in ("a", "b")} | {"still": image("still", "still"), "probe": image("probe", "probe", "tests/m5/probe/main.go")}
    evidence("images.json").write_text(json.dumps(found, indent=1) + "\n")
    return found


def approved(team, *references):
    """The platform approves an image with the first release that names it. One small app carries them all, one after the other."""
    known = json.loads(kubectl("get", "configmap", "image-decisions", "-n", "platform-system", "-o", "json")).get("data", {})
    for reference in references:
        if known.get(reference.split("@sha256:")[1]) != "approved":
            team.release("carrier", spec(reference, 1, SMALL))


def on_worker(worker, *words, ok=True):
    return run("docker", "exec", worker, *words, ok=ok)


def stock():
    """The digests that each worker has."""
    return {w: sorted({d.split("@")[1] for i in json.loads(on_worker(w, "crictl", "images", "-o", "json"))["images"] for d in i["repoDigests"]}) for w in WORKERS}


# --- time --------------------------------------------------------------------
class Schedule:
    """Asks at times that are fixed in advance, and each time in a thread of its own. So a slow answer delays nobody."""

    def __init__(self, every, count, ask, workers=32, first=None):
        self.every, self.count, self.ask, self.first, self.stopped = every, count, ask, first or time.monotonic() + 1, threading.Event()
        self.pool = concurrent.futures.ThreadPoolExecutor(workers)
        self.thread = threading.Thread(target=self.run, daemon=True)
        self.thread.start()
        atexit.register(self.stop)

    def run(self):
        for number in range(self.count):
            due = self.first + number * self.every
            if self.stopped.wait(max(0, due - time.monotonic())):
                return
            self.pool.submit(self.ask, number, due)

    def stop(self):
        self.stopped.set()
        self.pool.shutdown(wait=False, cancel_futures=True)

    def wait(self):
        self.thread.join()
        self.pool.shutdown(wait=True)


class Table:
    """A CSV file of the evidence. Every line is on the disk as soon as it is known."""

    def __init__(self, name, *columns):
        self.columns, self.lock, self.file = columns, threading.Lock(), open(evidence(name), "w", newline="")
        self.out = csv.DictWriter(self.file, columns, lineterminator="\n")
        self.out.writeheader()
        self.file.flush()

    def add(self, **values):
        assert not values.keys() - set(self.columns), values.keys() - set(self.columns)
        with self.lock:
            self.out.writerow({k: f"{v:.4f}" if isinstance(v, float) else {True: "yes", False: "no", None: ""}.get(v, v) if not isinstance(v, int) or isinstance(v, bool) else v for k, v in values.items()})
            self.file.flush()


class Mark:
    """clock.csv: what happened when, in a restore or an upgrade. figures.py computes the durations from it."""

    def __init__(self):
        self.table = None

    def __call__(self, what, when=None, told=False):
        """when is a moment that has passed already. told says that it comes from a report, which knows only the time of day."""
        self.table = self.table or Table("clock.csv", "mark", "time", "seconds")
        moment = when or now()
        self.table.add(mark=what, time=moment.isoformat(timespec="milliseconds"), seconds=None if told else time.monotonic() - (now() - moment).total_seconds())
        return moment

    def span(self, name):
        """One of the durations of the protocol, in seconds. Fails if it is too long."""
        [found] = [s for s in figures.spans(figures.rows(evidence("clock.csv"))) if s["what"] == name]
        assert found["kept"], found
        return found["seconds"]


# --- a client in the cluster --------------------------------------------------------------------
Answer = collections.namedtuple("Answer", "name number due sent done status version pod attempt problem")


class Probe:
    """Runs tests/m5/probe in a Pod of the tenant and keeps every line. The Pod is on one worker, and a test that
    stops a worker takes another one."""

    def __init__(self, space, reference, node=WORKERS[2], label="probe", **targets):
        self.space, self.name, self.found, self.lock = space, f"{label}-{time.strftime('%H%M%S')}".lower(), {}, threading.Lock()
        words = [f"{name.replace('_', '-')}={rest}" for name, rest in targets.items()]
        pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": self.name, "namespace": space}, "spec": {
            "nodeSelector": {"kubernetes.io/hostname": node}, "automountServiceAccountToken": False, "restartPolicy": "Never", "terminationGracePeriodSeconds": 5,
            "securityContext": {"runAsNonRoot": True, "runAsUser": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
            "containers": [{"name": "probe", "image": reference, "args": words, "resources": {"requests": {"cpu": "50m", "memory": "32Mi"}, "limits": {"cpu": "500m", "memory": "64Mi"}},
                            "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True, "capabilities": {"drop": ["ALL"]}}}]}}
        kubectl("apply", "-f", "-", stdin=json.dumps(pod))
        atexit.register(self.remove)
        kubectl("wait", "--for=condition=Ready", f"pod/{self.name}", "-n", space, "--timeout=120s")
        self.file, self.stopped = open(evidence(f"{label}.csv"), "a", newline=""), False
        if not self.file.tell():
            self.file.write(",".join(Answer._fields) + "\n")
        self.thread = threading.Thread(target=self.follow, daemon=True)
        self.thread.start()
        until(lambda: len({a.name for a in self.answers()}) == len(words), "the first answers", 30, 0.1)

    def hear(self, text):
        row = next(csv.reader([text]), [])
        if len(row) != len(Answer._fields):
            return
        a = Answer(row[0], int(row[1]), int(row[2]) / 1e9, int(row[3]) / 1e9, int(row[4]) / 1e9, int(row[5]), *row[6:])
        with self.lock:
            if (a.name, a.number) not in self.found:
                self.found[a.name, a.number] = a
                self.file.write(text)
                self.file.flush()

    def follow(self):
        """The connection to the log can break in a long run. Then it begins again, and known lines are skipped."""
        while not self.stopped:
            self.process = subprocess.Popen(["kubectl", "--context", "kind-sanad", "logs", "-f", self.name, "-n", self.space], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
            for text in self.process.stdout:
                self.hear(text)
            self.process.wait()
            if not self.stopped:
                time.sleep(1)

    def answers(self, name=None, since=0.0, before=float("inf")):
        """What was asked in this time, in the order of the questions."""
        with self.lock:
            found = list(self.found.values())
        return sorted((a for a in found if since <= a.due < before and name in (None, a.name)), key=lambda a: (a.due, a.name))

    def stop(self):
        """No more questions. Returns when the last answer is here."""
        if self.stopped:
            return
        self.stopped = True
        kubectl("exec", self.name, "-n", self.space, "--", "/fixture-service", "stop", ok=False)
        time.sleep(1)
        out = kubectl("logs", self.name, "-n", self.space, ok=False)
        for text in out.stdout.splitlines(keepends=True):
            self.hear(text)
        self.remove()
        self.process.kill()

    def remove(self):
        kubectl("delete", "pod", self.name, "-n", self.space, "--ignore-not-found", "--wait=false", ok=False)


def says(space, app):
    """What an app answers now, through its Service and a door that only an operator has."""
    door = subprocess.Popen(["kubectl", "--context", "kind-sanad", "port-forward", "-n", space, f"service/{app}", ":80"], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    try:
        port = re.search(r"127\.0\.0\.1:(\d+)", door.stdout.readline())[1]
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/", timeout=10) as answer:
            return json.load(answer)
    finally:
        door.terminate()


def good(answer, version=None):
    return answer.status == 200 and not answer.problem and (version is None or answer.version == version)


# --- which code this is about --------------------------------------------------------------------
def code(commit):
    """One number for everything that the platform runs."""
    lines = [line for line in run("git", "ls-tree", "-r", commit, "--", *figures.PLATFORM).splitlines() if figures.runs(line)]
    return hashlib.sha256("\n".join(lines).encode()).hexdigest()


def candidate():
    """What runs in the lab now, asked from the processes themselves. Every run of M5 keeps it."""
    out = {"commit of this folder": run("git", "rev-parse", "HEAD"), "code of this folder": code("HEAD"), "processes": {}}
    for pid in run("pgrep", "-f", "^lab/bin/").split():
        program = pathlib.Path(f"/proc/{pid}/cmdline").read_bytes().split(b"\0")[0].decode().rsplit("/", 1)[1]
        text = run("go", "version", "-m", f"/proc/{pid}/exe")
        build = dict(part.split("\t")[-1].split("=", 1) for part in text.splitlines() if "\tbuild\t" in part and "=" in part)
        out["processes"][program] = {"pid": int(pid), "commit": build.get("vcs.revision"), "changed": build.get("vcs.modified"), "code": code(build["vcs.revision"]),
                                     "sha256": hashlib.sha256(pathlib.Path(f"/proc/{pid}/exe").read_bytes()).hexdigest()}
    out["controller"] = json.loads(kubectl("get", "deployment", "application-controller", "-n", "platform-system", "-o", "json"))["spec"]["template"]["spec"]["containers"][0]["image"]
    evidence("candidate.json").write_text(json.dumps(out, indent=1) + "\n")
    codes = {p["code"] for p in out["processes"].values()} | {out["code of this folder"]}
    assert len(out["processes"]) == 6 and len(codes) == 1 and not any(p["changed"] == "true" for p in out["processes"].values()), f"the lab runs other code than this folder: {out}"
    return f"code {codes.pop()[:12]}, controller {out['controller'][-12:]}"


def now():
    return datetime.datetime.now(datetime.timezone.utc)


def age(text):
    """How long ago a time of an answer is, in seconds."""
    return (now() - datetime.datetime.fromisoformat(text)).total_seconds()


__all__ = ["FIXTURE", "MEASURED", "Mark", "OTHERS", "Person", "figures", "signing", "Probe", "SMALL", "Schedule", "Table", "Team", "WORKERS", "age", "approved", "candidate", "code", "forge", "good", "image", "images", "journal", "lab", "m1",
           "now", "objects", "on_worker", "says", "spec", "stock", "teams"]
