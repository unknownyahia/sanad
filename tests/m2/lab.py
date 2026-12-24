"""What the M2 checks share: signing in as a browser does, calling the API, and running the
platform's processes on this computer, each with its own login and its own secrets.
"""
import atexit
import base64
import hashlib
import html
import http.client
import http.cookiejar
import http.server
import json
import os
import pathlib
import re
import secrets
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request

import psycopg
import yaml

sys.path[1:1] = [str(pathlib.Path(__file__).resolve().parents[1] / "m0"), str(pathlib.Path(__file__).resolve().parents[2] / "scripts")]

import cut as cuts                                                  # noqa: E402
import lib                                                          # noqa: E402
from lib import ROOT, evidence, run, until                          # noqa: E402
import forge                                                        # noqa: E402
import journal as journals                                          # noqa: E402
import people                                                       # noqa: E402
from test_schema import uuid7                                       # noqa: E402

BIN = ROOT / "lab" / "m2" / "bin" / f"{forge.RUN}-{os.getpid()}"    # a later build must not replace it, and two tests can start in the same second
API = os.environ.get("TEST_API", "127.0.0.1:18081")                # beside the lab's own API. With another port, two tests can run at once


def build(*names):
    """Builds the platform's programs, as they are in the working folder."""
    BIN.mkdir(parents=True, exist_ok=True)
    run("go", "build", "-p", "4", "-trimpath", "-o", f"{BIN}/", *(f"./cmd/{n}" for n in names))


class Process:
    """One of the platform's programs. Its log goes into the evidence."""

    def __init__(self, name, label="", **options):
        """label tells several processes of one program apart, in the names of their logs."""
        self.name, self.label, self.process, self.env = name, name + label, None, {}
        self.options = {k.replace("_", "-"): v for k, v in options.items()}

    def start(self, **options):
        self.log = evidence(f"{self.label}.log")
        self.before = self.log.stat().st_size if self.log.exists() else 0
        command = [str(BIN / self.name), *(f"-{k}={v}" for k, v in {**self.options, **{k.replace('_', '-'): v for k, v in options.items()}}.items())]
        # A group of its own, so that a kill also ends the Git commands that it has started.
        self.process = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=open(self.log, "a"), stderr=subprocess.STDOUT, start_new_session=True, env={**os.environ, **self.env})
        atexit.register(self.stop, kill=True)
        return self

    def stop(self, kill=False):
        if self.process.poll() is None:
            os.killpg(self.process.pid, signal.SIGKILL if kill else signal.SIGTERM)
        return self.process.wait(60)

    def entries(self):
        """What this process has logged since its last start."""
        with open(self.log) as log:
            log.seek(self.before)
            return [json.loads(line) for line in log if line.startswith("{") and line.endswith("}\n")]


def login(journal, process, address=journals.ADDRESS):
    """The two options that every process takes for the journal."""
    return {"database": f"postgres://{journals.LOGINS[process]}@{address}/{journal.name}", "database-password-file": journals.password_file(process)}


def owner(journal):
    """The database's owner, for what no process may do, such as letting time pass."""
    return psycopg.connect(journal.address(journal.name), autocommit=True)


def git_worker(journal, folder, label="", database=journals.ADDRESS, forge_address=forge.HOST):
    return Process("git-worker", label, forge=f"http://{forge_address}", token_file=forge.KEYS / "git-worker.token", data=folder, **login(journal, "git_worker", database))


def api(journal, **options):
    """The platform API. It is ready when this returns."""
    process = Process("platform-api", **{"listen": API, "policy": journals.POLICY, **login(journal, "api"), **options}).start()
    until(lambda: call("GET", "/readyz")[0] == 200, "the API to be ready", 30, 0.1)
    return process


# --- signing in ----------------------------------------------------------------
class Stop(Exception):
    """The browser is sent back to the client, with the code in the address."""


class Browser:
    """Just enough of a browser for the sign-in page. It keeps cookies, and like a real one
    it sends those that need a secure connection to the loopback address as well."""

    def __init__(self, redirect):
        class Redirects(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, req, fp, code, msg, headers, newurl):
                if newurl.startswith(redirect):
                    raise Stop(newurl)
                return super().redirect_request(req, fp, code, msg, headers, newurl)
        policy = http.cookiejar.DefaultCookiePolicy(secure_protocols=("http", "https"))
        self.opener = urllib.request.build_opener(Redirects, urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar(policy)))

    def open(self, address, **form):
        data = urllib.parse.urlencode(form).encode() if form else None
        with self.opener.open(address, data, timeout=30) as answer:
            return answer.read().decode()


def sign_in(address, name, redirect):
    """Follows a sign-in link as a person does. Returns the address that the browser is sent to."""
    browser = Browser(redirect)
    page = browser.open(address)
    action = html.unescape(re.search(r'<form[^>]*action="([^"]+)"', page)[1])
    try:
        page = browser.open(action, username=name, password=people.secret(f"keycloak/{name}"))
    except Stop as sent:
        return str(sent)
    raise AssertionError("signed in without coming back: " + " ".join(re.sub(r"<[^>]+>", " ", page).split())[:200])


def tokens(name, client="sanad-cli", redirect="http://127.0.0.1:45871/callback"):
    """What a client gets for a person: an access token, an ID token and a refresh token."""
    verifier = secrets.token_urlsafe(48)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
    base = f"{people.ISSUER}/protocol/openid-connect"
    sent = sign_in(f"{base}/auth?" + urllib.parse.urlencode(dict(
        client_id=client, response_type="code", scope="openid", redirect_uri=redirect, state="s", code_challenge=challenge,
        code_challenge_method="S256")), name, redirect)
    code = urllib.parse.parse_qs(urllib.parse.urlparse(sent).query)["code"][0]
    with urllib.request.urlopen(f"{base}/token", urllib.parse.urlencode(dict(
            grant_type="authorization_code", client_id=client, code=code, redirect_uri=redirect, code_verifier=verifier)).encode(), timeout=30) as answer:
        return json.load(answer)


def part(token, number):
    """The header or the claims of a token, for a report. The signature stays out of it."""
    return json.loads(base64.urlsafe_b64decode(token.split(".")[number] + "=="))


def subject(name):
    return people.subject(name)


# --- calling the API ----------------------------------------------------------------
def call(method, path, token=None, body=None, address=API, **headers):
    """Returns the status and the decoded answer."""
    line = http.client.HTTPConnection(address, timeout=30)
    head = {"Content-Type": "application/json", **({"Authorization": f"Bearer {token}"} if token else {}), **{k.replace("_", "-"): v for k, v in headers.items()}}
    try:
        line.request(method, path, json.dumps(body) if body is not None else None, head)
        answer = line.getresponse()
        text = answer.read().decode()
        return answer.status, json.loads(text) if text else None
    finally:
        line.close()


class Person:
    """Somebody who has signed in. The token is renewed before it ends."""

    def __init__(self, name, address=API):
        self.name, self.address, self.until = name, address, 0

    def token(self):
        if time.monotonic() > self.until:
            found = tokens(self.name)
            self.access, self.until = found["access_token"], time.monotonic() + found["expires_in"] - 60
        return self.access

    def call(self, method, path, body=None, **headers):
        return call(method, path, self.token(), body, self.address, **headers)

    def request(self, path, body, key=None, epoch=None):
        """Sends a request that starts an operation, with a new key."""
        epoch = epoch or self.call("GET", "/v1/platform")[1]["recoveryEpoch"]
        return self.call("POST", path, body, Recovery_Epoch=epoch, Idempotency_Key=str(key or uuid7()))


# --- the command line ----------------------------------------------------------------
class Terminal:
    """Somebody at a terminal, where nothing but sanad can be found."""

    def __init__(self, name, folder, tenant, address=API):
        self.name, self.address, self.home = name, address, folder / f"home-{name}"
        (self.home / "bin").mkdir(parents=True, exist_ok=True)
        shutil.copy(BIN / "sanad", self.home / "bin")
        self.env = {"PATH": str(self.home / "bin"), "HOME": str(self.home), "SANAD_TENANT": tenant}
        self.session = self.home / ".config" / "sanad" / "session.json"

    def start(self, *args, **more):
        return subprocess.Popen([str(self.home / "bin" / "sanad"), *args], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                text=True, env={**self.env, **more})

    def sanad(self, *args, ends=0, **more):
        """Runs one command with JSON output. Returns the last answer."""
        command = self.start(*args, "--output", "json", **more)
        out, err = command.communicate(timeout=300)
        with open(evidence("commands.txt"), "a") as log:
            log.write(f"$ sanad {' '.join(args)}      # {self.name}, exit code {command.returncode}\n{out}{err}")
        assert command.returncode == ends, f"sanad {' '.join(args)} ended with {command.returncode} instead of {ends}: {out} {err}"
        return json.loads(out.splitlines()[-1])

    def login(self):
        """Follows the printed link as a person does, and lets the browser go back to sanad."""
        command = self.start("auth", "login", "--no-browser", "--api", f"http://{self.address}", "--output", "json")
        link = next(line.strip() for line in command.stderr if line.strip().startswith("http"))
        back = urllib.parse.parse_qs(urllib.parse.urlparse(link).query)["redirect_uri"][0]
        assert back.startswith("http://127.0.0.1:"), back
        with urllib.request.urlopen(sign_in(link, self.name, back), timeout=30) as page:
            assert "You are signed in" in page.read().decode()
        out, err = command.communicate(timeout=30)
        assert command.returncode == 0, err
        return json.loads(out)


class Loses(http.server.BaseHTTPRequestHandler):
    """Stands between sanad and the API, and loses answers after the API has given them."""
    left, keys, address = 0, [], API

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        line = http.client.HTTPConnection(Loses.address, timeout=30)
        line.request(self.command, self.path, body, dict(self.headers))
        answer = line.getresponse()
        text = answer.read()
        if self.command == "POST":
            Loses.keys.append((self.headers["Idempotency-Key"], answer.status))
            if Loses.left > 0:
                Loses.left -= 1
                self.close_connection = True
                self.connection.close()
                return
        self.send_response(answer.status)
        for name in ("Content-Type", "Retry-After"):
            if answer.headers[name]:
                self.send_header(name, answer.headers[name])
        self.send_header("Content-Length", str(len(text)))
        self.end_headers()
        self.wfile.write(text)

    do_GET = do_POST

    def log_message(self, *_):
        pass


def loses_answers(address=API):
    """Starts such a server on a free port. Loses.left says how many answers get lost."""
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Loses)
    server.handle_error = lambda *_: None
    Loses.left, Loses.keys, Loses.address = 0, [], address
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


# --- the servers, behind proxies ----------------------------------------------------------------
def cut_everywhere(book):
    """Proxies in front of every server that the merge service needs. cut.py explains them."""
    server, ca = journals.cluster()
    host, port = server.removeprefix("https://").split(":")
    return cuts.Cut(database=("127.0.0.1", 5432), forge=("127.0.0.1", 3000), store=("127.0.0.1", serve_store(book)),
                    cluster=(host, int(port), ssl.create_default_context(cafile=ca)))


def serve_store(book):
    """Git's own server in front of a journal's recovery store. Returns its port."""
    with socket.create_server(("127.0.0.1", 0)) as free:
        port = free.getsockname()[1]
    server = subprocess.Popen(["git", "daemon", f"--base-path={book.recovery()}", "--export-all", "--enable=receive-pack", "--listen=127.0.0.1", f"--port={port}"],
                              stderr=open(evidence("git-daemon.log"), "a"), start_new_session=True)
    atexit.register(os.killpg, server.pid, signal.SIGTERM)
    until(lambda: socket.create_connection(("127.0.0.1", port), 1).close() is None, "Git's server", 10, 0.05)
    return port


# --- the whole platform ----------------------------------------------------------------
class Platform:
    """Every process of the platform on this computer, with a journal, a ledger and tenants of its own."""
    ACCOUNTS = ("dana", "mona", "omar", "rita", "guest", "git-worker", "merge-service", "status-observer")

    def __init__(self, name):
        build("platform-api", "git-worker", "status-observer")
        journals.MergeService.build()
        self.numbers, self.journal, self.people, self.tenants = forge.accounts(*self.ACCOUNTS), journals.database(name), {}, {}
        self.data = lib.ROOT / "lab" / "m2" / "data" / f"{name}-{forge.RUN}"
        server, ca = journals.cluster()
        self.kubernetes = {"kubernetes": server, "kubernetes_ca": ca}

    def person(self, name):
        """Somebody with an account in Keycloak and one in the forge. Returns the ID in the journal."""
        if name not in self.people:
            who = self.journal.one("operator", "INSERT INTO platform.principals (issuer, subject, name) VALUES (%s, %s, %s) RETURNING id", people.ISSUER, subject(name), name)
            self.journal.sql("operator", "INSERT INTO platform.forge_accounts VALUES (%s, %s)", self.numbers[name], who)
            self.people[name] = who
        return self.people[name]

    def tenant(self, name, developers=("dana",), maintainers=("mona", "rita")):
        t = self.tenants[name] = Tenant(self, name, developers, maintainers)
        return t

    def onboard(self, name, developers=("dana",), maintainers=("mona", "rita"), **more):
        """Sets a tenant up with tenant-setup, as the operator does it."""
        setup = Setup(self, name).describe(developers, maintainers, **more)
        setup.run()
        self.journal.installed.add(setup.tenant)                # the harness has nothing left to do
        self.tenants[name] = Tenant.known(self, setup.tenant, developers, maintainers)
        return setup, self.tenants[name]

    def start(self, database=journals.ADDRESS, figures=0, **merge_service):
        """Starts all processes. Each one is also an attribute, so that a check can stop it.
        figures is the first of four ports on which they show their figures."""
        at = lambda n: {"metrics": f"127.0.0.1:{figures + n}"} if figures else {}
        self.api = api(self.journal, **login(self.journal, "api", database), **at(0))
        self.git_worker = git_worker(self.journal, self.data / "git-worker", database=database)
        self.git_worker.options.update(at(1))
        self.git_worker.start()
        self.merge_service = journals.MergeService(self.journal, self.data / "merge-service", **{"interval": "1s", **login(self.journal, "merge_service", database), **at(2), **merge_service}).start()
        self.observer = self.new_observer(**login(self.journal, "observer", database), **at(3)).start()

    def new_observer(self, label="", **options):
        return Process("status-observer", label, forge=f"http://{forge.HOST}", token_file=forge.KEYS / "status-observer.token", data=self.data / f"observer{label}",
                       kubernetes_token_file=journals.cluster_token("status-observer"), **{"interval": "1s", **self.kubernetes, **login(self.journal, "observer"), **options})

    def operator(self, text, *args):
        return self.journal.sql("operator", text, *args)


class Setup(Process):
    """tenant-setup for one description. It is a process, so that cut.py can interrupt it."""

    def __init__(self, platform, name, label="", journal=None, database=journals.ADDRESS, forge_address=forge.HOST):
        journal = journal or platform.journal
        super().__init__("tenant-setup", label, forge=f"http://{forge_address}", forge_in_cluster="http://sanad-forge:3000",
                         forge_token_file=forge.KEYS / "platform-operator.token", forge_password_file=ROOT / "lab" / "secrets" / "forge-admin",
                         forge_passwords=forge.KEYS, keycloak=people.ADDRESS, keycloak_password_file=ROOT / "lab" / "secrets" / "keycloak.env",
                         mirrors=journal.store / "mirrors", context=lib.CONTEXT, **login(journal, "operator", database))
        self.tenant, self.file, self.journal = f"{name}-{forge.RUN}", platform.data / f"{name}.yaml", journal

    @property
    def repository(self):
        """Only the journal knows it, because its name cannot be guessed."""
        return self.journal.one("operator", "SELECT repository FROM platform.tenants WHERE name = %s", self.tenant)

    def describe(self, developers=("dana",), maintainers=("mona", "rita"), **more):
        self.file.parent.mkdir(parents=True, exist_ok=True)
        self.file.write_text(yaml.safe_dump({"name": self.tenant, "developers": list(developers), "maintainers": list(maintainers), **more}))
        return self

    def start(self, **options):
        chosen = {**self.options, **options}
        self.log = evidence(f"{self.label}.log")
        self.process = subprocess.Popen([str(BIN / self.name), *(f"-{k}={v}" for k, v in chosen.items()), str(self.file)], stdin=subprocess.DEVNULL,
                                        stdout=open(self.log, "a"), stderr=subprocess.STDOUT, start_new_session=True)
        return self

    def run(self, ends=0):
        """Runs it to its end, and returns what it said."""
        log = evidence(f"{self.label}.log")
        before = len(log.read_text()) if log.exists() else 0
        code = self.start().process.wait(180)
        said = log.read_text()[before:]
        assert code == ends, f"exit code {code}: {said}"
        return said.splitlines()


class Tenant:
    """A tenant that Argo CD syncs, and what its people do with it."""

    def __init__(self, platform, name, developers, maintainers):
        self.platform, self.name = platform, f"{name}-{forge.RUN}"
        write = {who: "write" for who in {*developers, *maintainers, "git-worker", "merge-service"}}
        reader = "guest"                                        # until onboarding makes an account for Argo CD
        self.forge = forge.Tenant(self.name, {**write, "status-observer": "read", reader: "read"}, maintainers)
        self.id = platform.journal.tenant(self.forge, developer=[platform.person(who) for who in developers], maintainer=[platform.person(who) for who in maintainers])
        platform.journal.recovery()                             # the namespace, the mirror and all rights
        # The first maintainer reviews. The last one asks for removals, which need that role as well.
        self.developer, self.maintainer, self.remover = Person(developers[0]), maintainers[0], Person(maintainers[-1])
        documents = [d for d in yaml.safe_load_all((ROOT / "deploy" / "base" / "tenant.yaml").read_text().replace("TENANT", self.name).replace("REPOSITORY", self.forge.repo)) if d and d["apiVersion"].startswith("argoproj.io")]
        address = f"http://sanad-forge:3000/{self.forge.repo}.git"
        # Before the rest, as onboarding does it. Otherwise Argo CD first tries without it, and says for a while that it cannot read the repository.
        documents.insert(0, {"apiVersion": "v1", "kind": "Secret", "metadata": {"name": f"repository-{self.name}", "namespace": "argocd", "labels": {"argocd.argoproj.io/secret-type": "repository"}},
                          "stringData": {"type": "git", "url": address, "project": f"tenant-{self.name}", "username": reader, "password": forge.key(f"{reader}.token")}})
        lib.kubectl("apply", "-f", "-", stdin=json.dumps({"apiVersion": "v1", "kind": "List", "items": documents}))
        atexit.register(self.remove)

    @classmethod
    def known(cls, platform, name, developers, maintainers):
        """A tenant that tenant-setup has set up."""
        t = cls.__new__(cls)
        [(t.id, repository)] = platform.operator("SELECT id, repository FROM platform.tenants WHERE name = %s", name)
        t.platform, t.name, t.forge = platform, name, forge.Tenant.known(name, repository)
        t.developer, t.maintainer, t.remover = Person(developers[0]), maintainers[0], Person(maintainers[-1])
        atexit.register(lambda: lib.kubectl("delete", "namespace", name, "--ignore-not-found", "--wait=false"))
        atexit.register(t.remove)
        return t

    def remove(self):
        lib.kubectl("delete", "applications.argoproj.io,appprojects.argoproj.io", f"tenant-{self.name}", "-n", "argocd", "--ignore-not-found", "--wait=false")
        lib.kubectl("delete", "secret", f"repository-{self.name}", "-n", "argocd", "--ignore-not-found")

    # What people do.
    def path(self, *parts):
        return "/".join(["/v1/tenants", self.name, "applications", *parts])

    def create(self, app, image, **spec):
        return self.accepted(self.path(), {"name": app, "spec": wanted(image, **spec)})

    def change(self, app, image, **spec):
        return self.accepted(self.path(app, "changes"), {"baseRelease": self.app(app)["desiredRelease"], "spec": wanted(image, **spec)})

    def decommission(self, app):
        return self.accepted(self.path(app, "decommission"), {"baseRelease": self.app(app)["desiredRelease"], "confirmName": app}, self.remover)

    def accepted(self, path, body, who=None):
        status, answer = (who or self.developer).request(path, body)
        assert status == 202, (status, answer)
        return answer["id"]

    def approve(self, *operations):
        """A maintainer reads the proposals in the forge and approves them."""
        for operation in operations:
            self.reach(operation, "AwaitingApproval")
            number = self.platform.journal.state(operation)["number"]
            until(lambda: self.forge.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.1)
            forge.must(self.forge.review(self.maintainer, number))

    def merged(self, *operations, seconds=60):
        """Waits until the merge service has done its whole part, also if Argo CD stands still meanwhile."""
        for operation in operations:
            until(lambda: self.operation(operation)["state"] in ("Syncing", "ObservationUnknown"), "the merge", seconds, 0.2)

    # What they see.
    def operation(self, operation):
        status, answer = self.developer.call("GET", f"/v1/operations/{operation}")
        assert status == 200, (status, answer)
        return answer

    def app(self, name):
        status, answer = self.developer.call("GET", self.path(name))
        assert status == 200, (status, answer)
        return answer

    def reach(self, operation, state, reason=None, timeout=180):
        """Waits for a state, and for a reason if one is given. It fails at once if the operation ends in another state."""
        def there():
            nonlocal found
            found = self.operation(operation)
            return found["state"] == state and (reason is None or found.get("reason") == reason) or found["final"]
        found = None
        until(there, f"{state} {reason or ''}", timeout, 0.2)
        assert found["state"] == state and (reason is None or found.get("reason") == reason), f"it ended as {found['state']}, {found.get('reason')}, instead of {state}, {reason}"
        return found

    def health(self, app, status, reason=None, timeout=60):
        """Waits until the app has this health. Returns the whole answer."""
        def there():
            nonlocal found
            found = self.app(app)
            return found["health"]["status"] == status and found["health"].get("reason") == reason and found
        found = None
        try:
            return until(there, f"{app} to be {status} {reason or ''}", timeout, 0.2)
        except AssertionError:
            raise AssertionError(f"{app} is {found['health']} instead of {status}, {reason}") from None

    # What the operator and the cluster see.
    def kubectl(self, *args, **more):
        return lib.kubectl(*args, "-n", self.name, **more)

    def room(self, pods, touch=True):
        """How many Pods the cluster allows. The journal still promises the tenant what its file says.

        Kubernetes tries a Pod that found no room again after pauses that double each time, up to 17 minutes. It
        looks at once when somebody touches the ReplicaSet, so that a test need not wait that long."""
        self.kubectl("patch", "resourcequota", "tenant-quota", "--type=merge", "-p", json.dumps({"spec": {"hard": {"pods": str(pods)}}}))
        until(lambda: self.kubectl("get", "resourcequota", "tenant-quota", "-o", "jsonpath={.status.hard.pods}") == str(pods), "the cluster to have the new quota", 60, 0.1)
        if touch:
            self.kubectl("annotate", "replicasets", "-l", "sanad.internal/app", "--overwrite", f"sanad.internal/test-touch={time.time():.0f}")

    def pods(self, app):
        return [p for p in lib.objects("pods", "-n", self.name, "-l", f"sanad.internal/app={app}") if not p["metadata"].get("deletionTimestamp")]

    def pause(self, paused=True):
        """Argo CD leaves this tenant alone, as if it stood still, or goes on."""
        lib.kubectl("annotate", "applications.argoproj.io", f"tenant-{self.name}", "-n", "argocd", "--overwrite", "argocd.argoproj.io/skip-reconcile" + ("=true" if paused else "-"))

    def trail(self, operation):
        """The audit trail, as (from, to, reason, evidence)."""
        return self.platform.operator("""SELECT from_state, to_state, reason, evidence FROM platform.operation_events
            WHERE operation_id = %s ORDER BY sequence""", operation)


def wanted(image, replicas=2, port=8080, **config):
    """The spec that a developer writes for the test service. What is not here gets its default."""
    return {"image": getattr(image, "reference", image), "port": port, "scaling": {"mode": "fixed", "replicas": replicas}, "disruption": {"minAvailable": min(1, replicas - 1)},
            "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"cpu": "100m", "memory": "32Mi"}},
            "health": {"readinessPath": "/ready", "livenessPath": "/health", "startupPath": "/health"},
            "config": {"nonSecret": {k: str(v) for k, v in config.items()}, "secretRefs": []}}
