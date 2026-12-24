#!/usr/bin/env python3
"""Package 2.9: a tenant is set up, set up again, and gets other maintainers.

    tests/m2/m2_09_onboarding.py     # needs `make lab`, `make services` and `make controller`, about ten minutes

The description of a tenant is a file. tenant-setup brings it into force everywhere: in the
forge, the journal, the recovery store and the cluster.
"""
import base64
import contextlib
import json
import re
import subprocess
import threading
import time

import yaml

import lab
import cut as cuts
import forge
import journal as journals
from images import Image
from lib import check, evidence, kubectl, main, run, secret, until

ARGO = "applications.argoproj.io,appprojects.argoproj.io"


def everything(setup):
    """The whole state of a tenant, without what others write into it."""
    name, repo = setup.tenant, setup.repository
    ask = lambda path: forge.must(forge.api(forge.OPERATOR, "GET", path)).json
    repository = {k: v for k, v in ask(f"/repos/{repo}").items() if k not in ("updated_at", "size", "open_pr_counter", "owner")}
    rights = {who["login"]: ask(f"/repos/{repo}/collaborators/{who['login']}/permission")["permission"] for who in ask(f"/repos/{repo}/collaborators")}
    rules = [{k: v for k, v in rule.items() if k != "updated_at"} for rule in ask(f"/repos/{repo}/branch_protections")]
    objects = [json.loads(kubectl("get", "namespace", name, "-o", "json"))]
    objects += json.loads(kubectl("get", "configmap,serviceaccount,role,rolebinding,resourcequota,limitrange,networkpolicy", "-n", name, "-o", "json"))["items"]
    objects += json.loads(kubectl("get", ARGO, f"tenant-{name}", "-n", "argocd", "-o", "json"))["items"]
    objects += [json.loads(kubectl("get", "secret", f"repository-{name}", "-n", "argocd", "-o", "json"))]
    mirror = setup.journal.store / "mirrors" / f"{name}.git"
    q = lambda text: [[str(cell) for cell in row] for row in setup.journal.sql("operator", text, name)]
    return {
        "repository": repository, "rights": rights, "rules": rules, "main": ask(f"/repos/{repo}/branches/main")["commit"]["id"],
        # The cluster writes its status into some objects, so for them only what was asked for counts.
        "objects": {f"{o['kind']} {o['metadata']['name']}": json.dumps({k: v for k, v in o.items() if k not in ("metadata", "status")}, sort_keys=True) + str(o["metadata"].get("generation"))
                    if "status" in o else o["metadata"]["resourceVersion"] for o in objects if o["metadata"]["name"] not in ("kube-root-ca.crt", "default")},
        "mirror": (mirror / "config").read_text(),
        "tenant": q("SELECT * FROM platform.tenants WHERE name = %s"),
        "roles": q("SELECT p.name, m.role FROM platform.memberships m JOIN platform.tenants t ON t.id = m.tenant_id JOIN platform.principals p ON p.id = m.principal_id WHERE t.name = %s ORDER BY 1, 2"),
        "accounts": q("SELECT DISTINCT a.forge_user_id, a.principal_id FROM platform.forge_accounts a, platform.tenants t WHERE t.name = %s ORDER BY 1"),
    }


def standing(tenant, number):
    """Whose approvals the forge counts for a proposal at this moment."""
    found = forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{tenant.forge.repo}/pulls/{number}/reviews")).json
    return sorted({r["user"]["login"] for r in found if r["state"] == "APPROVED" and r["official"] and not r["dismissed"]})


def merge(tenant, number, head):
    """The call that only the merge service's account may make. Returns the forge's answer. After
    every change of the rule, the forge first looks at each proposal again."""
    def answer():
        nonlocal said
        said = forge.api("merge-service", "POST", f"/repos/{tenant.forge.repo}/pulls/{number}/merge", {"Do": "merge", "head_commit_id": head, "MergeTitleField": "x"})
        return "try again" not in said.message
    said = None
    until(answer, "a clear answer", 30, 0.2)
    return said


@check("one description sets a tenant up everywhere, and its first request goes all the way to Ready")
def _():
    global platform, setup, alpha, image, first_run
    lab.build("tenant-setup")
    platform = lab.Platform("m2_09")
    platform.journal.recovery()
    image = Image("a", like="a")
    started = time.monotonic()
    setup, alpha = platform.onboard("ob-alpha")
    took = time.monotonic() - started
    platform.start()
    operation = alpha.create("web", image)
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    first_run = everything(setup)
    assert first_run["rights"] == {"dana": "read", "mona": "read", "rita": "read", "git-worker": "read", "status-observer": "read", "argo-reader": "read", "merge-service": "write"}, first_run["rights"]
    evidence("tenant.json").write_text(json.dumps(first_run, indent=1) + "\n")
    return f"{took:.0f} s for the setup"


@check("a second run changes nothing, in none of the four stores")
def _():
    said = setup.run()
    assert said == [f"{setup.tenant}: nothing to change"], said
    after = everything(setup)
    assert after == first_run, {k: (first_run[k], after[k]) for k in after if after[k] != first_run[k]}
    assert "web" in alpha.kubectl("get", "configmap", "app-lifecycles", "-o", "jsonpath={.data}")


@check("a maintainer who has just approved a proposal is removed: the approval no longer counts, for the forge and for the merge service")
def _():
    platform.merge_service.stop()
    operation = alpha.change("web", image, COLOUR="blue")
    alpha.reach(operation, "AwaitingApproval")
    now = platform.journal.state(operation)
    until(lambda: alpha.forge.proposal(now["number"])["mergeable"], "the forge to call it mergeable", 60, 0.1)
    forge.must(alpha.forge.review("mona", now["number"]))
    assert standing(alpha, now["number"]) == ["mona"]
    said = setup.describe(maintainers=["rita", "omar"]).run()
    assert standing(alpha, now["number"]) == [], said
    refused = merge(alpha, now["number"], now["head"])
    assert refused.status == 405 and "approvals" in refused.message, (refused.status, refused.message)
    again = alpha.forge.review("mona", now["number"])
    assert again.status in (403, 404), (again.status, again.text[:200])         # she has no other role here
    platform.merge_service.start()
    time.sleep(8)
    waits = alpha.operation(operation)
    assert (waits["state"], waits["reason"]) == ("AwaitingApproval", "awaiting_review"), waits
    alpha.maintainer = "rita"
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    said = setup.run()
    assert said == [f"{setup.tenant}: nothing to change"], said
    return f"the forge says: {refused.message}"


@check("somebody who stays as a developer can still comment, but not approve")
def _():
    platform.merge_service.stop()
    setup.describe(developers=["dana", "omar"], maintainers=["rita"]).run()
    operation = alpha.change("web", image, COLOUR="red")
    alpha.reach(operation, "AwaitingApproval")
    now = platform.journal.state(operation)
    until(lambda: alpha.forge.proposal(now["number"])["mergeable"], "the forge to call it mergeable", 60, 0.1)
    said = forge.must(alpha.forge.review("omar", now["number"]))
    assert not said.json["official"] and standing(alpha, now["number"]) == []
    assert merge(alpha, now["number"], now["head"]).status == 405
    platform.merge_service.start()
    alpha.approve(operation)
    alpha.reach(operation, "Ready")


@check("a maintainer approves without a pause while they are removed, 15 times: afterwards no approval of theirs stands")
def _():
    beta_setup, beta = platform.onboard("ob-beta")
    platform.merge_service.stop()
    operations = [beta.create(f"race-{n}", image) for n in range(3)]
    numbers = []
    for operation in operations:
        beta.reach(operation, "AwaitingApproval")
        numbers.append(platform.journal.state(operation)["number"])
    given, stop = [], threading.Event()

    def approve(number):
        while not stop.is_set():
            answer = beta.forge.review("mona", number)
            given.append((answer.ok and answer.json["official"], answer.status))
            time.sleep(0.02)                                    # the forge gets slower with every review that it has to list
    in_between = 0
    for n in range(15):
        beta_setup.describe(maintainers=["mona", "rita"]).run()
        stop.clear()
        threads = [threading.Thread(target=approve, args=(number,)) for number in numbers]
        [t.start() for t in threads]
        until(lambda: all("mona" in standing(beta, number) for number in numbers), "the first approvals", 30, 0.05)
        before = len(given)
        beta_setup.describe(maintainers=["rita"]).run()
        in_between += sum(1 for official, _ in given[before:] if official)
        time.sleep(0.3)
        stop.set()
        [t.join() for t in threads]
        left = [standing(beta, number) for number in numbers]
        assert left == [[]] * 3, (n, left)
    assert in_between > 0, "no approval was given during a removal, so the check has shown nothing"
    platform.merge_service.start()
    for operation in operations:
        beta.platform.journal.withdraw(operation, "dana")
    return f"{len(given)} approvals, {in_between} of them counted and were given during a removal"


@check("the setup is killed at every step of a new tenant: the next run completes it, and it is like every other one")
def _():
    book = journals.database("m2_09_cut")
    book.recovery()
    line, numbers = cuts.Cut(database=("127.0.0.1", 5432), forge=("127.0.0.1", 3000)), iter(range(1, 1000))

    def shape(state):
        """What has to be the same for every tenant, so without its times and IDs."""
        same = {k: state[k] for k in ("rights", "roles", "mirror")}
        same["rules"] = [{k: v for k, v in rule.items() if k != "created_at"} for rule in state["rules"]]
        same["objects"] = sorted(state["objects"])
        same["tenant"] = state["tenant"][0][3:4] + state["tenant"][0][5:]
        same["repository"] = {k: v for k, v in state["repository"].items() if k.startswith(("has_", "allow_", "private", "default_", "empty"))}
        return json.dumps(same, sort_keys=True)

    def begin():
        for table in ("memberships", "forge_accounts", "principals"):       # people are new only once, and every run has to take the same steps
            book.sql("operator", f"DELETE FROM platform.{table}")
        work = lab.Setup(platform, f"ob-cut-{next(numbers)}", "-cut", book, line.address("database"), line.address("forge")).describe()
        victim.file, victim.tenant = work.file, work.tenant
        return work

    def right(work):
        whole = lab.Setup(platform, "unused", "-repair", book)
        whole.file, whole.tenant = work.file, work.tenant
        whole.run()
        assert whole.run() == [f"{work.tenant}: nothing to change"]
        found = re.sub(work.tenant, "TENANT", re.sub(r"\b" + work.tenant + "-[a-z2-7]{8}/apps", "REPOSITORY", shape(everything(whole))))
        assert found.count("REPOSITORY") == 1, found                        # in the journal, with the random end that nobody can guess
        wanted.append(found) if not wanted else None
        assert found == wanted[0], [(a, b) for a, b in zip(json.loads(found).items(), json.loads(wanted[0]).items()) if a != b]
        left.append(work.tenant)
        if len(left) > 3:
            forget(left.pop(0))

    @contextlib.contextmanager
    def nobody(_):
        yield
    wanted, left = [], []
    victim = lab.Setup(platform, "unused", "-cut", book, line.address("database"), line.address("forge"))
    steps = cuts.every_step(line, victim, begin, lambda work: victim.process.poll() is not None, right, nobody)
    evidence("steps.txt").write_text("\n".join(f"kill at {times}. {message}" for message, times in steps) + "\n")
    [forget(name) for name in left]
    return f"{len(steps)} steps"


def forget(name):
    kubectl("delete", "namespace", name, "--ignore-not-found", "--wait=false")
    kubectl("delete", ARGO, f"tenant-{name}", "-n", "argocd", "--ignore-not-found", "--wait=false")
    kubectl("delete", "secret", f"repository-{name}", "-n", "argocd", "--ignore-not-found")


@check("somebody has changed the rule, the rights or the cluster by hand: the next run puts everything back")
def _():
    repo, before = alpha.forge.repo, everything(setup)
    # The setup repairs what contracts/forge-rule.json names. A setting that it does not name would be a gap.
    [rule] = forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{repo}/branch_protections")).json
    named = json.loads((lab.lib.ROOT / "contracts" / "forge-rule.json").read_text())
    assert set(rule) - set(named) == {"branch_name", "status_check_contexts", "created_at", "updated_at"}, set(rule) ^ set(named)
    forge.must(forge.api(forge.OPERATOR, "PATCH", f"/repos/{repo}/branch_protections/%7Bmain%7D", {"required_approvals": 0, "apply_to_admins": False}))
    forge.must(forge.api(forge.OPERATOR, "PATCH", f"/repos/{repo}/branch_protections/%7Bmain%7D", {
        "unprotected_file_patterns": "apps/*", "merge_whitelist_teams": ["Owners"], "approvals_whitelist_teams": ["Owners"], "push_whitelist_usernames": ["rita"]}))
    forge.must(forge.api(forge.OPERATOR, "POST", f"/repos/{repo}/branch_protections", {"rule_name": "main", "enable_push": True}))
    forge.must(forge.api(forge.OPERATOR, "PUT", f"/repos/{repo}/collaborators/guest", {"permission": "admin"}))
    forge.must(forge.api(forge.OPERATOR, "PATCH", f"/repos/{repo}", {"allow_rebase": True}))
    # Owners of the organization can change the rule, and the members of the repository do not show them.
    organization = repo.split("/")[0]
    [owners] = [t["id"] for t in forge.must(forge.api(forge.OPERATOR, "GET", f"/orgs/{organization}/teams")).json if t["permission"] == "owner"]
    forge.must(forge.api(forge.OPERATOR, "PUT", f"/teams/{owners}/members/mona"))       # she has no role here any more
    assert forge.api("mona", "GET", f"/repos/{repo}").json["permissions"]["admin"]
    alpha.kubectl("delete", "networkpolicy", "tenant-boundary")
    said = setup.run()
    after = everything(setup)
    for part in ("rights", "rules", "roles", "tenant", "main"):
        same = lambda rules: [{k: v for k, v in r.items() if k != "created_at"} for r in rules] if part == "rules" else rules
        assert same(after[part]) == same(before[part]), (part, before[part], after[part])
    assert after["repository"]["allow_rebase"] is False and "NetworkPolicy tenant-boundary" in after["objects"]
    assert forge.api("mona", "GET", f"/repos/{repo}").status == 404 and f"forge: mona no longer owns {repo}" in said, said
    assert [m["login"] for m in forge.must(forge.api(forge.OPERATOR, "GET", f"/orgs/{organization}/members")).json] == [forge.OPERATOR]
    return f"{len(said)} changes"


@check("Argo CD's token reads the repository of its own tenant and does nothing else, and a lost one is replaced")
def _():
    token = lambda: base64.b64decode(json.loads(kubectl("get", "secret", f"repository-{setup.tenant}", "-n", "argocd", "-o", "json"))["data"]["password"]).decode()
    own, other = setup.repository, next(t.forge.repo for name, t in platform.tenants.items() if name == "ob-beta")
    ask = lambda method, path, body=None: with_token(token(), method, path, body)
    assert ask("GET", f"/repos/{own}").status == 200
    refused = {f"{method} {path}": ask(method, path, body).status for method, path, body in (
        ("GET", f"/repos/{other}", None), ("GET", "/user", None), ("GET", f"/orgs/{own.split('/')[0]}/members", None),
        ("POST", f"/repos/{own}/pulls/1/reviews", {"event": "APPROVED"}), ("PATCH", f"/repos/{own}", {"private": False}))}
    assert all(status in (401, 403, 404) for status in refused.values()), refused
    pushed = subprocess.run(["git", "-C", alpha.forge.local.path, "push", "-q", f"http://x:{token()}@{forge.HOST}/{own}.git", f"{alpha.forge.first}:refs/for/main/op-x"], capture_output=True, text=True)
    assert pushed.returncode != 0
    old = token()
    kubectl("patch", "secret", f"repository-{setup.tenant}", "-n", "argocd", "--type=merge", "-p", json.dumps({"stringData": {"password": "0" * 40}}))
    said = setup.run()
    assert token() not in (old, "0" * 40) and ask("GET", f"/repos/{own}").status == 200, said


def with_token(token, method, path, body):
    """A call to the forge with a token that belongs to no file of the lab."""
    line = forge.http.client.HTTPConnection(forge.HOST, timeout=30)
    line.request(method, "/api/v1" + path, json.dumps(body) if body is not None else None, {"Authorization": f"token {token}", "Content-Type": "application/json"})
    answer = line.getresponse()
    return forge.Answer(answer.status, answer.read().decode())


@check("a mistake is found before anything is changed, or leaves the tenant closed with the reason")
def _():
    typo = lab.Setup(platform, "ob-typo").describe(maintainers=["nobody-of-that-name"])
    said = typo.run(ends=1)
    assert "nobody-of-that-name" in said[-1] and platform.operator("SELECT count(*) FROM platform.tenants WHERE name = %s", typo.tenant)[0][0] == 0, said
    # Two people cannot share an account, because then one could approve the other's request.
    shared = lab.Setup(platform, "ob-shared").describe(maintainers=["rita"], forgeAccounts={"rita": ["dana"]})
    said = shared.run(ends=1)
    status, reason = platform.operator("SELECT status, reason FROM platform.tenants WHERE name = %s", shared.tenant)[0]
    assert status == "Failed" and "belongs to somebody else" in reason, (status, reason, said)
    shared.describe(maintainers=["rita"]).run()
    assert platform.operator("SELECT status, reason FROM platform.tenants WHERE name = %s", shared.tenant)[0] == ("Active", None)
    # A repository that has another beginning is not taken over, and neither is an organization of somebody else.
    strange, taken = lab.Setup(platform, "ob-strange"), lab.Setup(platform, "ob-taken")
    for name in (strange.tenant, taken.tenant):                 # with a name that somebody could have guessed
        platform.operator("INSERT INTO platform.tenants (name, namespace, repository) VALUES (%s, %s, %s)", name, name, f"{name}/apps")
    forge.must(forge.api(forge.OPERATOR, "POST", "/orgs", {"username": strange.tenant, "visibility": "private"}))
    forge.must(forge.api(forge.OPERATOR, "POST", f"/orgs/{strange.tenant}/repos", {"name": "apps", "private": True, "default_branch": "main", "auto_init": True}))
    said = strange.describe().run(ends=1)
    assert "did not begin with apps/README.md" in said[-1], said
    forge.must(forge.api(forge.OPERATOR, "POST", "/orgs", {"username": taken.tenant, "visibility": "private"}))
    [owners] = [t["id"] for t in forge.must(forge.api(forge.OPERATOR, "GET", f"/orgs/{taken.tenant}/teams")).json]
    forge.must(forge.api(forge.OPERATOR, "PUT", f"/teams/{owners}/members/guest"))
    forge.must(forge.api(forge.OPERATOR, "DELETE", f"/orgs/{taken.tenant}/members/{forge.OPERATOR}"))
    said = taken.describe().run(ends=1)
    assert "belongs to somebody else" in said[-1] and forge.api(forge.OPERATOR, "GET", f"/repos/{taken.tenant}/apps").status == 404, said
    [forget(name) for name in (shared.tenant, strange.tenant, taken.tenant)]


@check("two forge accounts of one person count as one, and another quota reaches the cluster and the previews")
def _():
    fits = lambda: alpha.developer.call("POST", f"/v1/tenants/{setup.tenant}/previews", {"name": "big", "spec": lab.wanted(image, replicas=12)})[1]["requested"]["withinQuota"]
    assert fits()
    said = setup.describe(developers=["dana"], maintainers=["rita", "mona"], forgeAccounts={"dana": ["dana", "dana-2"]}, quota={"pods": 12, "cpu": "2", "memory": "4Gi"}).run()
    people = platform.operator("SELECT count(DISTINCT principal_id), count(*) FROM platform.forge_accounts WHERE forge_user_id = ANY (%s)", [forge.accounts("dana", "dana-2")[n] for n in ("dana", "dana-2")])[0]
    assert people == (1, 2), people
    hard = json.loads(alpha.kubectl("get", "resourcequota", "tenant-quota", "-o", "json"))["spec"]["hard"]
    assert (hard["pods"], hard["requests.cpu"], hard["limits.cpu"], hard["requests.memory"]) == ("12", "2", "4", "4Gi"), hard
    assert not fits()                               # an update needs room for one Pod more
    return f"{len(said)} changes"


@check("no output holds a password or a token")
def _():
    text = "".join(file.read_text() for file in lab.lib.EVIDENCE.glob("*.log"))
    hidden = [forge.key(name.name) for name in forge.KEYS.iterdir()] + [secret("forge-admin"), secret("keycloak.env").split("=", 1)[1], secret("database")]
    hidden += [base64.b64decode(s["data"]["password"]).decode() for s in json.loads(kubectl("get", "secrets", "-n", "argocd", "-l", "argocd.argoproj.io/secret-type=repository", "-o", "json"))["items"]]
    assert not [1 for one in hidden if one in text], "a secret is in the output"


if __name__ == "__main__":
    main()
