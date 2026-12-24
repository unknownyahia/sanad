"""The operation journal for the M0 checks, and the parts of the API and the Git worker
that the checks need: accept a request, prepare its proposal, withdraw it.

Each run uses its own database with all migrations, so earlier runs stay readable.
Every process has its own login, as docs/internals.md describes.

M0 ran its checks with a prototype of the merge service. Since package 2.6 they run with the
finished one. It cannot work without a recovery ledger and the cluster, so every journal here
also gets a ledger in a local folder, and every tenant its objects in the lab cluster.
"""
import atexit
import base64
import hashlib
import json
import os
import pathlib
import signal
import ssl
import subprocess
import threading
import uuid

import psycopg

import cut as cuts
import forge
import reference as ref
import signing
import test_kubernetes as k8s
from lib import CONTEXT, ROOT, evidence, kubectl, run, secret, until
from test_ledger import Ledger, git
from test_merge_rules import proposal_commit
from test_schema import migrate, uuid7

ADDRESS = "127.0.0.1:5432"
EPOCH = "1-" + "a" * 32
POLICY = run("git", "rev-parse", "HEAD")
LOGINS = {p: f"sanad_{p}" for p in ("api", "git_worker", "merge_service", "observer", "operator")}


def password_file(process):
    """The same files that `make database` uses, because the logins belong to the whole server."""
    return ROOT / "lab" / "secrets" / "journal" / process


def password(process):
    return forge.key(password_file(process))


k8s.CONTEXT = CONTEXT
# The fixtures name images that do not exist, such as 111... These are all of them.
IMAGES = [digit * 64 for digit in "0123456789abcdef"]


class Journal:
    def __init__(self, name):
        self.name, self.local, self.ledger, self.installed, self.turn = name, threading.local(), None, set(), threading.Lock()
        self.store = ROOT / "lab" / "m0" / "recovery" / name
        with psycopg.connect(self.address(), autocommit=True) as db:
            db.execute(f'CREATE DATABASE "{name}"')
        with psycopg.connect(self.address(name), autocommit=True) as db:
            migrate(db)
            for process, login in LOGINS.items():
                if not db.execute("SELECT 1 FROM pg_roles WHERE rolname = %s", [login]).fetchone():
                    db.execute(f"CREATE ROLE {login} LOGIN PASSWORD '{password(process)}'")
                db.execute(f"GRANT platform_{process} TO {login}")
        self.sql("operator", "INSERT INTO platform.platform_state (recovery_epoch, ledger_commit, write_mode) VALUES (%s, 'none', 'open')", EPOCH)

    def recovery(self):
        """Creates the ledger, which already has a decision for the fixtures' images, and what each tenant needs."""
        with self.turn:
            if self.ledger is None:
                bare(self.store / "ledger.git")
                self.ledger = Ledger(self.store / "ledger", self.store / "ledger.git", "lab")
                self.ledger.commit("environment.json", {"environment": "lab"}, "Create the ledger")
                self.ledger.commit("epoch.json", {"epoch": EPOCH}, "First epoch")
                for digest in IMAGES:
                    self.ledger.commit(f"images/{digest}.json", {"state": "approved", "signer": "nobody"}, f"Image {digest[:12]} is approved")
                git(self.ledger.path, "push", "-q", "origin", "HEAD:main")
                self.sql("operator", "UPDATE platform.platform_state SET ledger_commit = %s", self.ledger.head())
                atexit.register(self.forget)
            for name, in self.sql("operator", "SELECT name FROM platform.tenants"):
                if name not in self.installed:
                    bare(self.store / "mirrors" / f"{name}.git")
                    k8s.install(name)
                    atexit.register(lambda name=name: kubectl("delete", "namespace", name, "--ignore-not-found", "--wait=false"))
                    self.installed.add(name)
        return self.store

    def forget(self):
        """Takes the images that this run has decided about out of the cluster's list again."""
        known = {name[7:-5] for name in git(self.store / "ledger.git", "ls-tree", "-r", "--name-only", "main", "images/").split()}
        listed = json.loads(kubectl("get", "configmap", "image-decisions", "-n", "platform-system", "-o", "json")).get("data") or {}
        gone = known & set(listed) - set(IMAGES)                    # other runs need the fixtures' images, which exist nowhere
        kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p", json.dumps({"data": dict.fromkeys(gone)}))

    @staticmethod
    def address(name="postgres"):
        return f"postgresql://postgres:{secret('database')}@{ADDRESS}/{name}"

    def sql(self, process, text, *args):
        """Runs one statement as a process and returns its rows. Each thread has its own connections."""
        links = self.local.__dict__.setdefault("links", {})
        if process not in links:
            login = LOGINS[process]
            links[process] = psycopg.connect(f"postgresql://{login}:{password(process)}@{ADDRESS}/{self.name}", autocommit=True)
        found = links[process].execute(text, args)
        return found.fetchall() if found.description else []

    def one(self, process, text, *args):
        return self.sql(process, text, *args)[0][0]

    def person(self, name, *accounts):
        """One person and the forge accounts that belong to them. accounts are the forge's numbers."""
        who = self.one("operator", "INSERT INTO platform.principals (issuer, subject, name) VALUES ('lab', %s, %s) RETURNING id", name, name)
        for account in accounts:
            self.sql("operator", "INSERT INTO platform.forge_accounts VALUES (%s, %s)", account, who)
        return who

    def tenant(self, repository, **roles):
        """repository is a forge.Tenant. roles maps developer or maintainer to a list of people."""
        number = self.one("operator", "INSERT INTO platform.tenants (name, namespace, repository, first_commit, status) VALUES (%s, %s, %s, %s, 'Active') RETURNING id",
                          repository.name, repository.name, repository.repo, repository.first)
        for role, people in roles.items():
            for who in people:
                self.sql("operator", "INSERT INTO platform.memberships VALUES (%s, %s, %s)", number, who, role)
        return number

    def state(self, operation):
        row = self.sql("operator", "SELECT state, reason, merge_commit, proposal_number, proposal_head FROM platform.operations WHERE id = %s", operation)[0]
        return dict(zip(("state", "reason", "merge_commit", "number", "head"), row))

    def result(self, operation):
        """The state, or "merged" for every state after the merge. M0 is not about what follows then."""
        now = self.state(operation)
        return "merged" if now["merge_commit"] else now["state"]

    def accept(self, tenant_id, app, requester, kind="create", base=None, image="1" * 64, **changes):
        """What the API does with a valid request. Returns the operation's ID."""
        spec = {k: v for k, v in ref.load("a-first")["spec"].items() if k not in ("lifecycle", "release")}
        spec = ref.normalize({**spec, "image": spec["image"][:-64] + image, **changes})
        digest = hashlib.sha256(json.dumps(spec, sort_keys=True).encode()).digest()
        fingerprint = "v1:" + digest.hex()
        number, result = self.sql("api", "SELECT * FROM platform.accept_operation(%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)",
                                  tenant_id, app, kind, requester, EPOCH, uuid7(), digest, json.dumps(spec), fingerprint, base, POLICY)[0]
        assert result == "created", result
        return number

    def proposal_commit(self, repository, operation):
        """The commit that Git worker in docs/internals.md prescribes, built by the reference code."""
        row = self.sql("git_worker", """SELECT type, app_name, lifecycle_id, base_release, spec, floor(extract(epoch FROM created_at))::bigint
                       FROM platform.operations WHERE id = %s""", operation)[0]
        kind, app, lifecycle, base, spec, created = row
        spec["lifecycle"] = {"id": lifecycle, "state": "Decommissioned" if kind == "decommission" else "Active"}
        spec["release"] = {"id": f"rel-{operation}", "strategy": "rolling"}
        resource = {"apiVersion": f"{ref.GROUP}/v1alpha1", "kind": "Application", "metadata": {"name": app, "namespace": repository.name}, "spec": spec}
        history = dict(self.sql("git_worker", "SELECT release_id, merge_commit FROM platform.operations WHERE merge_commit IS NOT NULL"))
        recorded = {"id": str(operation), "type": kind, "app": app, "base_release": base, "created_at": created, "resource": resource}
        repository.local.git("update-ref", "refs/heads/main", repository.first) if not base else repository.fetch()
        return proposal_commit(repository.local, recorded, history)

    def prepare(self, repository, operation):
        """What the Git worker does: push the proposal, then record it. Returns number and head."""
        moved = self.one("git_worker", "SELECT platform.move_operation(%s, 'Accepted', 'PreparingChange', NULL, 'git-worker')", operation)
        assert moved, "somebody else moved it"
        number, head = repository.open_proposal(str(operation), self.proposal_commit(repository, operation))
        self.sql("git_worker", "SELECT platform.move_operation(%s, 'PreparingChange', 'AwaitingApproval', NULL, 'git-worker', %s)",
                 operation, json.dumps({"proposal_number": number, "proposal_head": head}))
        return number, head

    def withdraw(self, operation, actor="requester"):
        return self.one("api", "SELECT platform.close_before_merge(%s, 'Cancelled', 'withdrawn', %s)", operation, actor)


def bare(folder):
    """An empty repository as the recovery store has them: its history can only grow."""
    folder.mkdir(parents=True)
    run("git", "init", "-q", "--bare", "-b", "main", folder)
    for setting, value in (("denyNonFastForwards", "true"), ("denyDeletes", "true"), ("hideRefs", "refs"), ("hideRefs", "!refs/heads/main")):
        git(folder, "config", "--add", f"receive.{setting}", value)


def cluster():
    """The address of the API server, and the options that a process needs for it."""
    config = json.loads(kubectl("config", "view", "--raw", "--minify", "-o", "json"))["clusters"][0]["cluster"]
    ca = ROOT / "lab" / "m0" / "cluster-ca.crt"
    ca.write_bytes(base64.b64decode(config["certificate-authority-data"]))
    return config["server"], ca


def cluster_token(account):
    """A new token of a process's own account. It has no more rights than platform.yaml gives it."""
    file = ROOT / "lab" / "secrets" / "cluster" / account
    file.parent.mkdir(exist_ok=True, mode=0o700)
    fresh = file.with_name(f"{account}.{uuid.uuid4()}")
    fresh.touch(mode=0o600)
    fresh.write_text(kubectl("create", "token", account, "-n", "platform-system", "--duration=12h"))
    return fresh.rename(file)


# Where once() can make the service stand still: the first message after that moment. The names
# are those of cut.py, which writes every number as N, also the one in /api/v1.
PLACES = {"after-claim": "to the forge: GET /pulls/N", "before-merge": "to the forge: POST /pulls/N/merge",
          "before-list": "to the cluster: PATCH /api/vN/namespaces/platform-system/configmaps/image-decisions"}


class MergeService:
    """The Go program. once() runs it for one look, start() and stop() as a process."""
    # A later build must not replace it, and two tests can start in the same second.
    binary = ROOT / "lab" / "m0" / "bin" / f"{forge.RUN}-{os.getpid()}" / "merge-service"

    def __init__(self, journal, data, **options):
        self.journal, self.process = journal, None
        self.data = pathlib.Path(data)
        self.data.mkdir(parents=True, exist_ok=True)
        store = journal.recovery()
        self.server, ca = cluster()
        self.options = {"forge": f"http://{forge.HOST}", "token-file": forge.KEYS / "merge-service.token",
                        "database": f"postgres://{LOGINS['merge_service']}@{ADDRESS}/{journal.name}",
                        "database-password-file": password_file("merge_service"), "data": self.data, "policy": POLICY,
                        "ledger": store / "ledger.git", "mirrors": store / "mirrors", "images": store / "images",
                        "image-key": signing.KEYS / "release.pub", "image-builder": signing.BUILDER,
                        "kubernetes": self.server, "kubernetes-ca": ca, "kubernetes-token-file": cluster_token("merge-service"),
                        **{k.replace("_", "-"): v for k, v in options.items()}}

    @classmethod
    def build(cls):
        cls.binary.parent.mkdir(parents=True, exist_ok=True)
        run("go", "build", "-p", "4", "-trimpath", "-o", cls.binary, "./cmd/merge-service")

    def command(self, *more, **options):
        chosen = {**self.options, **{k.replace("_", "-"): v for k, v in options.items()}}
        return [str(self.binary), *(f"-{k}={str(v).lower() if v is True else v}" for k, v in chosen.items()), *more]

    def once(self, act=None, crash=False, pause=None, **options):
        """One look at every repository. Returns the log. With pause, the service stands still
        at that place until act() has returned. With crash, it dies there. The proxies of
        cut.py do that from outside, so the program itself knows nothing of it."""
        before = evidence("merge-service.log").stat().st_size if evidence("merge-service.log").exists() else 0
        if pause:
            line = self.line = self.__dict__.get("line") or self.cut()
            line.start(self, (PLACES[pause], 1), "kill" if crash else "freeze", once=True, forge=f"http://{line.address('forge')}",
                       kubernetes=f"http://{line.address('cluster')}", kubernetes_ca="", **options)
            until(lambda: line.acted.is_set() or self.process.poll() is not None, "the service to come to the pause", 120, 0.01)
            assert line.acted.is_set(), "the service never came to the pause: " + self.log.read_text()[before:][-400:]
            if not crash:
                act()
                line.release()
        else:
            self.start(once=True, **options)
        code = self.process.wait(120)
        said = self.log.read_text()[before:]
        assert code == (-9 if crash else 0), said[-800:]
        return [json.loads(text) for text in said.splitlines() if text.startswith("{")]

    def cut(self):
        """Proxies in front of the forge and the cluster."""
        host, port = self.server.removeprefix("https://").split(":")
        return cuts.Cut(forge=("127.0.0.1", 3000), cluster=(host, int(port), ssl.create_default_context(cafile=self.options["kubernetes-ca"])))

    def start(self, name="merge-service.log", **options):
        self.log = evidence(name)
        # A group of its own, so that a kill also ends the Git and cosign commands that it has started.
        self.process = subprocess.Popen(self.command(**options), stdin=subprocess.DEVNULL, stdout=open(self.log, "a"), stderr=subprocess.STDOUT,
                                        start_new_session=True)
        atexit.register(self.stop, kill=True)
        return self

    def stop(self, kill=False):
        if self.process.poll() is None:
            os.killpg(self.process.pid, signal.SIGKILL if kill else signal.SIGTERM)
        return self.process.wait(60)

    def entries(self):
        return [json.loads(line) for line in self.log.read_text().splitlines() if line.startswith("{")]


def database(name):
    """A new journal named after the check and the time of the run."""
    return Journal(f"{name}_{forge.RUN}")


def new_operation_id():
    return str(uuid.uuid4())


os.environ.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_SYSTEM=os.devnull, GIT_TERMINAL_PROMPT="0", LC_ALL="C")
