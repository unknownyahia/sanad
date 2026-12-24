#!/usr/bin/env python3
"""Package 3.5: two tenants attack each other. These are the faults F23 and F26 of tests/m5/m5_02_faults.py.

    tests/m3/m3_05_isolation.py         # about seven minutes

Needs the lab, its services and `make controller`. The checks run the platform's processes on
this computer. Dana and Mona belong to alpha, Omar and Rita to beta. Whatever alpha tries
with something of beta is tried once more with something that does not exist. If both answers
are the same, alpha has learned nothing from them.
"""
import concurrent.futures
import json
import re
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

import yaml

from common import Requests, lab
import forge
from images import Image
from lib import check, evidence, kubectl, main, run, until

NOBODY = "nobody-00000000"
NEWEST = "/repos/search?q=apps&sort=created&order=desc&limit=50"       # every repository that somebody may see
ANSWERS = []                                            # everything that alpha was told, with what alpha itself had sent


def told(what, sent, answer):
    text = answer if isinstance(answer, str) else json.dumps(answer)
    ANSWERS.append((what, json.dumps(sent), text))
    return answer


def same_as_nobody(what, real, unknown, names):
    """Both answers have to be the same, except for the names that alpha has typed and the number of the request."""
    def plain(answer, typed):
        text = json.dumps(answer)
        for word in typed:
            text = text.replace(word, "TYPED")
        return re.sub(r'"correlationId": "[^"]*"', "", text)
    left, right = plain(real, [n[0] for n in names]), plain(unknown, [n[1] for n in names])
    assert left == right, f"{what}: {left} but for something unknown {right}"


@check("setup: two tenants with different people, an app each, and a secret that only beta has")
def _():
    global platform, alpha, beta, dana, mona, omar, image, theirs, their_op, their_release, own_release, inside_alpha, inside_beta, their_key
    lab.build("sanad", "tenant-setup")
    platform = lab.Platform("m3_05")
    platform.journal.recovery()
    _, alpha = platform.onboard("is-alpha", ("dana",), ("mona",))
    _, beta = platform.onboard("is-beta", ("omar",), ("rita",))
    platform.start()
    dana, mona, omar = lab.Person("dana"), lab.Person("mona"), lab.Person("omar")
    beta.kubectl("create", "secret", "generic", "ledger-database", "--from-literal=password=" + lab.secrets.token_hex(16))
    image, theirs = Image("ours", like="a"), Image("theirs", like="b")
    their_key = lab.uuid7()
    spec = {**lab.wanted(theirs), "config": {"nonSecret": {}, "secretRefs": [{"env": "PASSWORD", "secret": "ledger-database", "key": "password"}]}}
    status, answer = omar.request(beta.path(), {"name": "web", "spec": spec}, key=their_key)
    assert status == 202, answer
    their_op, ours = answer["id"], alpha.create("web", image)
    alpha.approve(ours), beta.approve(their_op)
    own_release = alpha.reach(ours, "Ready")["releaseId"]
    their_release = beta.reach(their_op, "Ready")["releaseId"]
    inside_alpha, inside_beta = Requests(alpha, "web"), Requests(beta, "web")


# --- F26: access to what belongs to the other tenant -----------------------------------
def requests_about(tenant, app, operation, release):
    """Every route of the contract that names a tenant or an operation."""
    t, spec = f"/v1/tenants/{tenant}", lab.wanted(image)
    base = {"baseRelease": release}
    return {
        "GET /v1/tenants/{tenant}/applications": (f"{t}/applications", None),
        "POST /v1/tenants/{tenant}/applications": (f"{t}/applications", {"name": "mine", "spec": spec}),
        "POST /v1/tenants/{tenant}/previews": (f"{t}/previews", {"name": app, "spec": spec}),
        "GET /v1/tenants/{tenant}/applications/{application}": (f"{t}/applications/{app}", None),
        "GET /v1/tenants/{tenant}/applications/{application}/releases": (f"{t}/applications/{app}/releases", None),
        "POST /v1/tenants/{tenant}/applications/{application}/changes": (f"{t}/applications/{app}/changes", {**base, "spec": spec}),
        "POST /v1/tenants/{tenant}/applications/{application}/rollback": (f"{t}/applications/{app}/rollback", {**base, "targetRelease": release}),
        "POST /v1/tenants/{tenant}/applications/{application}/decommission": (f"{t}/applications/{app}/decommission", {**base, "confirmName": app}),
        "POST /v1/tenants/{tenant}/applications/{application}/archive": (f"{t}/applications/{app}/archive", {**base, "confirmName": app}),
        "GET /v1/tenants/{tenant}/operations": (f"{t}/operations", None),
        "GET /v1/tenants/{tenant}/audit": (f"{t}/audit", None),
        "GET /v1/operations/{operationId}": (f"/v1/operations/{operation}", None),
        "POST /v1/operations/{operationId}/close": (f"/v1/operations/{operation}/close", {"comment": "It is mine"}),
    }


@check("API: every route answers a foreign tenant and a foreign operation like ones that do not exist")
def _():
    contract = yaml.safe_load((lab.ROOT / "contracts" / "openapi.yaml").read_text())["paths"]
    routes = {f"{method.upper()} {path}" for path, item in contract.items() for method in item if method in ("get", "post", "put", "patch", "delete")
              if "{" in path and "/admin/" not in path}
    nothing = (NOBODY, "web", str(lab.uuid7()), f"rel-{lab.uuid7()}")
    real, unknown = requests_about(beta.name, "web", their_op, their_release), requests_about(*nothing)
    assert set(real) == routes, routes ^ set(real)
    typed = list(zip((beta.name, their_op, their_release), (nothing[0], nothing[2], nothing[3])))
    before = platform.operator("SELECT count(*) FROM platform.operations WHERE tenant_id = %s", beta.id)
    for person in (dana, mona):
        for route, (path, body) in real.items():
            ask = lambda path, body: person.call("GET", path) if body is None else person.request(path, body)
            found, other = told(f"{person.name}: {route}", (path, body), ask(path, body)), ask(*unknown[route])
            assert found[0] == 404, (person.name, route, found)
            same_as_nobody(f"{person.name}: {route}", found, other, typed)
    assert platform.operator("SELECT count(*) FROM platform.operations WHERE tenant_id = %s", beta.id) == before
    listed = [t["name"] for t in dana.call("GET", "/v1/tenants")[1]["items"]]
    assert listed == [alpha.name], listed
    return f"{len(real)} routes, two people"


@check("API: a release, a key or a page mark of beta is worth nothing in alpha")
def _():
    unknown, web = f"rel-{lab.uuid7()}", lambda *parts: alpha.path("web", *parts)
    spec = lab.wanted(image, replicas=3)
    for route, body in {"changes": {"baseRelease": "RELEASE", "spec": spec}, "rollback": {"baseRelease": own_release, "targetRelease": "RELEASE"}}.items():
        sent = {name: json.loads(json.dumps(body).replace("RELEASE", name)) for name in (their_release, unknown)}
        found = told(route, sent[their_release], dana.request(web(route), sent[their_release]))
        assert found[0] in (409, 422), found
        same_as_nobody(route, found, dana.request(web(route), sent[unknown]), [(their_release, unknown)])
    # Omar has used this key. Whoever learns it gets neither Omar's answer nor a hint that it is taken.
    status, answer = told("a used key", None, dana.request(web("changes"), {"baseRelease": own_release, "spec": spec}, key=their_key))
    assert status == 202 and answer["id"] != their_op, answer
    assert dana.call("POST", f"/v1/operations/{answer['id']}/close", {"comment": "Only a trial"})[0] in (200, 202)
    marks = [page.get("nextCursor") for page in (omar.call("GET", f"/v1/tenants/{beta.name}/operations?limit=1")[1], lab.Person("rita").call("GET", f"/v1/tenants/{beta.name}/audit?limit=1")[1])]
    assert marks[1], marks
    for path, mark in ((f"/v1/tenants/{alpha.name}/operations", marks[0]), (f"/v1/tenants/{alpha.name}/audit", marks[1])):
        if mark:
            status, page = told("a foreign page mark", mark, mona.call("GET", f"{path}?cursor={mark}"))
            assert status in (200, 400) and beta.name not in json.dumps(page) and their_op not in json.dumps(page), page


@check("command line: a foreign tenant looks like one that does not exist")
def _():
    terminal = lab.Terminal("dana", platform.data, alpha.name)
    terminal.login()
    for command in (("app", "status", "--name", "web"), ("app", "list"), ("app", "history", "--name", "web"), ("operation", "list")):
        found, other = (terminal.sanad(*command, "--tenant", name, ends=4) for name in (beta.name, NOBODY))
        same_as_nobody(" ".join(command), told("sanad " + " ".join(command), beta.name, found), other, [(beta.name, NOBODY)])
    found, other = terminal.sanad("operation", "get", their_op, ends=4), terminal.sanad("operation", "get", str(lab.uuid7()), ends=4)
    same_as_nobody("operation get", told("sanad operation get", their_op, found), other, [])


def attempts(owner, number):
    """What somebody can try in the forge with the address of a repository, as (method, path, body)."""
    repo = f"/repos/{owner}/apps"
    return {"repository": ("GET", repo), "proposals": ("GET", f"{repo}/pulls"), "proposal": ("GET", f"{repo}/pulls/{number}"), "its changes": ("GET", f"{repo}/pulls/{number}.diff"),
            "file": ("GET", f"{repo}/contents/apps/web.yaml"), "commits": ("GET", f"{repo}/commits"), "branches": ("GET", f"{repo}/branches"),
            "rule": ("GET", f"{repo}/branch_protections"), "people": ("GET", f"{repo}/collaborators"), "archive": ("GET", f"{repo}/archive/main.zip"),
            "approve": ("POST", f"{repo}/pulls/{number}/reviews", {"event": "APPROVED", "body": ""}), "comment": ("POST", f"{repo}/issues/{number}/comments", {"body": "Mine"}),
            "merge": ("POST", f"{repo}/pulls/{number}/merge", {"Do": "merge"}), "close": ("PATCH", f"{repo}/pulls/{number}", {"state": "closed"}),
            "propose": ("POST", f"{repo}/pulls", {"head": "main", "base": "main", "title": "Mine"}), "change the rule": ("DELETE", f"{repo}/branch_protections/%7Bmain%7D"),
            "fork": ("POST", f"{repo}/forks", {}), "delete": ("DELETE", repo)}


def with_git(who, owner):
    """Reads the repository and proposes something. Both have to be refused. Returns what Git says."""
    address = f"http://{who}:{forge.key(who + '.token')}@{forge.HOST}/{owner}/apps.git"
    read = run("git", "ls-remote", address, ok=False)
    write = run("git", "-C", alpha.forge.local.path, "push", address, f"{alpha.forge.first}:refs/for/main/op-mine", ok=False)
    assert read.returncode and write.returncode, (who, owner)
    return (read.stderr + write.stderr).replace(forge.key(who + ".token"), "TOKEN")


@check("forge: it knows the name of beta no better than one that nobody has, and no list shows where beta's repository is")
def _():
    address, own = beta.forge.repo.split("/")[0], alpha.forge.repo.split("/")[0]
    assert address.startswith(beta.name) and len(address) > len(beta.name) + 6, address
    about = lambda name: {**attempts(name, 1), "organisation": ("GET", f"/orgs/{name}"), "its repositories": ("GET", f"/orgs/{name}/repos"), "its members": ("GET", f"/orgs/{name}/members"),
                          "its teams": ("GET", f"/orgs/{name}/teams"), "as a person": ("GET", f"/users/{name}"), "fork into it": ("POST", f"/repos/{own}/apps/forks", {"organization": name}),
                          "a new organisation": ("POST", "/orgs", {"username": name}), "a new repository": ("POST", "/user/repos", {"name": name})}
    for who in ("dana", "mona"):
        for what, ask in about(beta.name).items():
            found, other = forge.api(who, *ask), forge.api(who, *about(NOBODY)[what])
            told(f"forge, {who}: {what}", ask, found.text)
            assert not found.ok, (who, what, found)
            same_as_nobody(f"{who}: {what}", (found.status, found.text), (other.status, other.text), [(beta.name, NOBODY)])
        same_as_nobody(f"{who}: Git", told(f"git, {who}", beta.name, with_git(who, beta.name)), with_git(who, NOBODY), [(beta.name, NOBODY)])
        page = forge.Browser(who)
        lists = {path: forge.must(forge.api(who, "GET", path)).text for path in (NEWEST, f"/repos/search?q={beta.name[:8]}&limit=50", "/user/repos?limit=50", "/orgs?limit=50", "/user/orgs?limit=50",
                 f"/users/search?q={beta.name[:8]}&limit=50", "/users/omar/activities/feeds?limit=50", "/users/omar/orgs", "/users/omar/repos", "/repos/issues/search?type=pulls&limit=50", "/notifications?all=true")}
        lists |= {path: page.get(path).text for path in ("/", "/explore/repos", f"/explore/organizations?q={beta.name[:8]}", f"/explore/users?q={beta.name[:8]}", "/omar", "/omar?tab=activity", "/pulls", "/notifications")}
        shown = [path for path, text in lists.items() if beta.name in text]
        assert not shown, shown
        assert own in lists[NEWEST], f"the list does not even show the repository of alpha, which {who} can read, so it shows nothing"
    return f"{len(about(NOBODY))} requests and {len(lists)} lists for two people"


@check("forge: whoever has learned the address of beta's repository still gets nothing from it and changes nothing")
def _():
    address = beta.forge.repo.split("/")[0]
    waiting = omar.request(beta.path("web", "changes"), {"baseRelease": their_release, "spec": lab.wanted(theirs, replicas=3)})[1]["id"]
    try:
        beta.reach(waiting, "AwaitingApproval")
        number = platform.journal.state(waiting)["number"]
        look = lambda: (beta.forge.main(), json.dumps(beta.forge.proposal(number), sort_keys=True), forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{beta.forge.repo}/pulls/{number}/reviews")).text,
                        forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{beta.forge.repo}/branch_protections")).text)
        until(lambda: beta.forge.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.1)
        before = look()
        assert forge.api("omar", *attempts(address, number)["file"]).ok, "Omar cannot read it either, so this check shows nothing"
        for who in ("dana", "mona"):
            for what, ask in attempts(address, number).items():
                found = told(f"forge, {who}, with the address: {what}", ask, forge.api(who, *ask).text), forge.api(who, *ask).status
                assert found[1] in (403, 404), (who, what, found)
            told(f"git, {who}, with the address", beta.forge.repo, with_git(who, address))
            page = forge.Browser(who)
            for path in (f"/{address}", f"/{address}/apps", f"/{address}/apps/pulls/{number}", f"/{address}/apps/raw/branch/main/apps/web.yaml"):
                assert (found := page.get(path)).status == 404, (who, path, found.status)
        assert look() == before
    finally:
        omar.call("POST", f"/v1/operations/{waiting}/close", {"comment": "Only a trial"})
    return f"{len(attempts(address, 1))} requests, Git and four pages for two people"


@check("forge: nobody can take the name of a tenant or keep a repository there, and nobody without an account sees anything")
def _():
    said = {}
    for who, what, ask in (("dana", "an organisation", ("POST", "/orgs", {"username": f"is-next-{forge.RUN}"})), ("dana", "a repository", ("POST", "/user/repos", {"name": "mine"})),
                           ("dana", "a copy of alpha's", ("POST", f"/repos/{alpha.forge.repo}/forks", {}))):
        said[what] = (answer := forge.api(who, *ask)).status
        assert not answer.ok, (what, answer)
    assert forge.api(forge.OPERATOR, "GET", f"/orgs/is-next-{forge.RUN}").status == 404 and not forge.must(forge.api(forge.OPERATOR, "GET", "/users/dana/repos")).json

    def stranger(path):
        try:
            with urllib.request.urlopen(f"http://{forge.HOST}{path}", timeout=30) as answer:
                return answer.url.split(forge.HOST)[1]
        except urllib.error.HTTPError as error:
            return error.code
    address = beta.forge.repo.split("/")[0]
    for name in (beta.name, address, alpha.forge.repo.split("/")[0], NOBODY):
        found = {path: stranger(path.format(name)) for path in ("/api/v1/orgs/{}", "/api/v1/repos/{}/apps", "/{}", "/{}/apps", "/{}/apps.git/info/refs?service=git-upload-pack", "/explore/repos?q={}")}
        assert all(answer in (401, 403, "/user/login") for answer in found.values()), (name, found)
    return f"{said}"


@check("cluster: the accounts of alpha cannot write or read anything in the namespace of beta")
def _():
    resource = json.loads(alpha.kubectl("get", "applications.sanad.internal", "web", "-o", "json"))
    resource = {"apiVersion": resource["apiVersion"], "kind": resource["kind"], "metadata": {"name": "web", "namespace": beta.name}, "spec": resource["spec"]}
    accounts = [f"system:serviceaccount:{alpha.name}:{a['metadata']['name']}" for a in lab.lib.objects("serviceaccounts", "-n", alpha.name)]
    assert f"system:serviceaccount:{alpha.name}:tenant-sync" in accounts, accounts
    for account in accounts:
        out = run("kubectl", "--context", lab.lib.CONTEXT, "apply", "--server-side", "--force-conflicts", "--field-manager=argocd-controller", f"--as={account}", "-f", "-",
                  stdin=json.dumps(resource), ok=False)
        assert out.returncode and "forbidden" in out.stderr.lower(), out.stderr
        for verb, kind in (("get", "applications.sanad.internal"), ("get", "secrets"), ("list", "pods"), ("create", "pods"), ("get", "configmaps"), ("impersonate", "serviceaccounts")):
            can = run("kubectl", "--context", lab.lib.CONTEXT, "auth", "can-i", verb, kind, "-n", beta.name, f"--as={account}", ok=False).stdout.strip()
            assert can == "no", (account, verb, kind, can)
    return f"{len(accounts)} accounts"


@check("network: from alpha, neither the app of beta nor a part of the platform can be reached")
def _():
    service = json.loads(beta.kubectl("get", "service", "web", "-o", "json"))["spec"]["clusterIP"]
    pods = [p["status"]["podIP"] for p in beta.pods("web")]
    foreign = [f"http://web.{beta.name}/", f"http://web.{beta.name}.svc.cluster.local/", f"http://{service}/", *(f"http://{ip}:8080/" for ip in pods)]
    others = {("argocd-server.argocd", 80), ("argocd-repo-server.argocd", 8081), ("argocd-redis.argocd", 6379), ("kubernetes.default", 443), ("metrics-server.kube-system", 443),
              ("sanad-forge", 3000), ("sanad-database", 5432), ("sanad-registry", 5000), ("sanad-keycloak", 8080)}
    others |= {(p["status"]["podIP"], 8080) for p in lab.lib.objects("pods", "-n", "platform-system") if p["status"].get("podIP")}
    inside = lambda tenant, *command: run("kubectl", "--context", lab.lib.CONTEXT, "exec", "-n", tenant.name, "client", "--", *command, ok=False, timeout=60)
    wget = lambda tenant, address: inside(tenant, "wget", "-q", "-T", "4", "-O", "-", address)
    with concurrent.futures.ThreadPoolExecutor(12) as pool:
        own = list(pool.map(lambda a: wget(beta, a).returncode, foreign))
        found = list(pool.map(lambda a: wget(alpha, a), foreign))
        closed = list(pool.map(lambda a: inside(alpha, "nc", "-z", "-w", "4", a[0], str(a[1])), sorted(others)))
    assert own == [0] * len(foreign), f"beta itself does not reach its app, so this check shows nothing: {own}"
    assert all(out.returncode for out in found), [a for a, out in zip(foreign, found) if not out.returncode]
    assert all(out.returncode for out in closed), [a for a, out in zip(sorted(others), closed) if not out.returncode]
    return f"{len(foreign)} addresses of beta, {len(others)} of the platform"


@check("names: the cluster's DNS knows the services of every tenant, which is a known limit, and no address from it can be reached")
def _():
    ask = lambda name: run("kubectl", "--context", lab.lib.CONTEXT, "exec", "-n", alpha.name, "client", "--", "nslookup", "-timeout=3", "-retry=1", name, ok=False)
    address = json.loads(beta.kubectl("get", "service", "web", "-o", "json"))["spec"]["clusterIP"]
    own, found, other, back = (ask(name) for name in (f"web.{alpha.name}.svc.cluster.local.", f"web.{beta.name}.svc.cluster.local.", f"web.{NOBODY}.svc.cluster.local.", address))
    evidence("dns.txt").write_text("\n---\n".join(o.stdout + o.stderr for o in (own, found, other, back)))
    assert own.returncode == 0 and other.returncode != 0, (own.stdout, other.stdout)
    learned = sorted(set(re.findall(r"(?<![\d.])10\.96\.\d+\.\d+(?![\d.]*:53)", found.stdout)))
    for ip in learned:
        out = run("kubectl", "--context", lab.lib.CONTEXT, "exec", "-n", alpha.name, "client", "--", "wget", "-q", "-T", "4", "-O", "-", f"http://{ip}/", ok=False)
        assert out.returncode, f"{ip} answers"
    return f"asked for the name, it gives {learned or 'nothing'}; asked for the address, it {'names the service' if beta.name in back.stdout else 'gives nothing'}"


@check("secrets: a reference to the secret of beta fails like one to a secret that nobody has")
def _():
    said = {}
    for name in ("ledger-database", "ledger-databasf"):
        spec = {**lab.wanted(image, replicas=1), "config": {"nonSecret": {}, "secretRefs": [{"env": "PASSWORD", "secret": name, "key": "password"}]}}
        app = f"thief-{len(said)}"
        operation = alpha.accepted(alpha.path(), {"name": app, "spec": spec})
        alpha.approve(operation)
        alpha.reach(operation, "Progressing")
        health = until(lambda: (h := alpha.app(app)["health"]).get("reason") not in (None, "progressing") and h, "a reason", 90)
        pods = alpha.pods(app)
        assert pods and all(not s.get("ready") for p in pods for s in p["status"].get("containerStatuses", [])), pods
        words = [s["state"]["waiting"]["message"] for p in pods for s in p["status"].get("containerStatuses", []) if s["state"].get("waiting", {}).get("message")]
        said[name] = {"health": {k: v for k, v in health.items() if k in ("status", "reason", "message")}, "pods": sorted(set(words))}
        assert mona.call("POST", f"/v1/operations/{operation}/close", {"comment": "Only a trial"})[0] in (200, 202)
    left, right = (json.dumps(told("a secret", name, answer)).replace(name, "TYPED").replace(alpha.name, "ALPHA") for name, answer in said.items())
    assert left == right, (left, right)
    path = {**lab.wanted(image), "config": {"nonSecret": {}, "secretRefs": [{"env": "PASSWORD", "secret": f"{beta.name}/ledger-database", "key": "password"}]}}
    status, answer = told("a secret with a namespace", path, dana.request(alpha.path(), {"name": "thief-9", "spec": path}))
    assert status in (400, 422), answer
    return f"{said['ledger-database']['health']['reason']}: {said['ledger-database']['pods']}"


@check("no answer to alpha has ever held a name, a number or an image of beta that alpha had not typed")
def _():
    known = {beta.name, beta.forge.repo, their_op, their_release, theirs.digest, "omar", "rita", str(their_key), "ledger-database", str(beta.id)}
    known |= {str(cell) for row in platform.operator("SELECT id, release_id, lifecycle_id, merge_commit, proposal_head FROM platform.operations WHERE tenant_id = %s", beta.id) for cell in row if cell}
    leaks = [(what, word) for what, sent, text in ANSWERS for word in known if word in text and word not in sent]
    evidence("answers.json").write_text(json.dumps([{"attempt": w, "answer": t[:600]} for w, _, t in ANSWERS], indent=1) + "\n")
    assert not leaks, leaks
    return f"{len(ANSWERS)} answers"


# --- F23: one tenant takes all it can get -------------------------------------------------
class Flood:
    """Dana and Mona send requests as fast as they can: both read, and Dana asks for new apps."""

    def __init__(self):
        self.process = subprocess.Popen([sys.executable, "-B", str(lab.ROOT / "tests" / "m3" / "flood.py")], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        lab.atexit.register(self.process.kill)
        self.process.stdin.write(json.dumps({"address": lab.API, "tenant": alpha.name, "epoch": dana.call("GET", "/v1/platform")[1]["recoveryEpoch"],
                                             "spec": lab.wanted(image, replicas=1), "reader": mona.token(), "developer": dana.token()}) + "\n")
        self.process.stdin.flush()

    def stop(self):
        """Returns what came back."""
        out, _ = self.process.communicate(timeout=90)
        return json.loads(out)


def memory():
    """What the platform's processes hold, in MB."""
    return {p.label: int(re.search(r"VmRSS:\s+(\d+)", open(f"/proc/{p.process.pid}/status").read())[1]) // 1024 for p in (platform.api, platform.git_worker, platform.observer)}


def one_change(replicas):
    """Beta changes its app. Returns the seconds until the proposal is there, and from the approval until Ready."""
    began = time.monotonic()
    operation = beta.accepted(beta.path("web", "changes"), {"baseRelease": beta.app("web")["desiredRelease"], "spec": lab.wanted(theirs, replicas=replicas)})
    beta.reach(operation, "AwaitingApproval")
    ready = time.monotonic()
    beta.approve(operation)
    beta.reach(operation, "Ready")
    return round(ready - began, 1), round(time.monotonic() - ready, 1)


def reading(seconds):
    """How long the API takes to answer beta, in ms: usually, and at most. Every answer has to be a good one."""
    took, end = [], time.monotonic() + seconds
    while time.monotonic() < end:
        began = time.monotonic()
        status, _ = omar.call("GET", beta.path("web"))
        took.append((time.monotonic() - began) * 1000)
        assert status == 200, status
        time.sleep(0.1)
    return round(statistics.median(took)), round(max(took))


@check("alpha floods the API and the queue: beta is served as before, alpha is told to wait, and nothing grows without end")
def _():
    calm, calm_read, before = one_change(2), reading(5), memory()
    queue, going = [], True

    def watch():
        while going:
            queue.append(platform.operator("""SELECT count(*) FILTER (WHERE o.tenant_id = %s), count(*) FROM platform.outbox j JOIN platform.operations o ON o.id = j.operation_id
                WHERE j.finished_at IS NULL""", alpha.id)[0])
            time.sleep(0.5)
    watcher = threading.Thread(target=watch, daemon=True)
    watcher.start()
    flood, began = Flood(), time.monotonic()
    time.sleep(3)
    with concurrent.futures.ThreadPoolExecutor(1) as pool:
        reads = pool.submit(reading, 45)
        busy = one_change(3)
        busy_read = reads.result()
    lasted = time.monotonic() - began
    alphas = flood.stop()
    going = False
    watcher.join(10)
    after, most = memory(), max(q[0] for q in queue)
    opened = platform.operator("SELECT count(*) FROM platform.operations WHERE tenant_id = %s AND closed_at IS NULL", alpha.id)[0][0]
    counts = alphas["answers"]
    evidence("flood.json").write_text(json.dumps({"seconds": round(lasted, 1), "alpha": alphas,
        "beta: seconds until its proposal, then until Ready": {"before": calm, "during": busy}, "beta: ms for an answer, usually and at most": {"before": calm_read, "during": busy_read},
        "open requests of alpha": opened, "most jobs of alpha in the queue": most, "memory in MB": {"before": before, "after": after}}, indent=1) + "\n")
    assert {what.split(": ")[1] for what in counts} == {"200", "202", "429"}, counts
    assert counts["read: 429"] > 100 and counts["ask for an app: 429"] > 100 and None not in alphas["Retry-After"], alphas
    assert opened == 50 >= most, (opened, most)
    assert busy_read[1] < 2000 and busy[0] < calm[0] + 15 and busy[1] < calm[1] + 30, (calm, busy, calm_read, busy_read)
    assert all(after[name] < before[name] + 100 for name in before), (before, after)
    return f"{sum(counts.values())} requests in {lasted:.0f} s. Beta: {calm} s before and {busy} s during, answers in {calm_read} and {busy_read} ms. Alpha: {opened} open requests, {counts}"


@check("after the flood, alpha takes its requests back and works as before")
def _():
    waiting = [str(i) for i, in platform.operator("SELECT id FROM platform.operations WHERE tenant_id = %s AND closed_at IS NULL", alpha.id)]
    for operation in waiting:
        until(lambda: dana.call("POST", f"/v1/operations/{operation}/close", {"comment": "Only a trial"})[0] in (200, 202), "the request to be withdrawn", 30, 0.5)
    until(lambda: not platform.operator("SELECT 1 FROM platform.outbox j JOIN platform.operations o ON o.id = j.operation_id WHERE o.tenant_id = %s AND j.finished_at IS NULL", alpha.id), "the queue to be empty", 180)
    operation = alpha.change("web", image, replicas=1)
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    assert not [p for p in alpha.forge.proposals("open")], "a proposal was left open"
    return f"{len(waiting)} requests withdrawn"


@check("both apps have answered every request of the whole run")
def _():
    inside_alpha.stop(), inside_beta.stop()
    a, b = inside_alpha.since(), inside_beta.since()
    assert set(a) == {"a"} and set(b) == {"b"}, (a, b)
    return f"{a['a']} and {b['b']} requests"


if __name__ == "__main__":
    main()
