#!/usr/bin/env python3
"""The checkpoint of M2, on the lab's own platform.

    tests/m2/checkpoint.py           # about two minutes

Needs the lab, its services and `make controller`, then `make platform` in another terminal,
and both tenants: `make tenant FILE=deploy/local/team-alpha.yaml` and the same for team-beta.

One person submits a change, another approves it, and the command line reports that exact
release as Ready. The other tenant stays as it was. On the way an answer gets lost and
somebody goes around the platform.
"""
import json
import pathlib
import subprocess
import tempfile
import time
import urllib.parse

import psycopg
import yaml

import lab
import forge
import journal as journals
from images import Image
from lib import ROOT, check, evidence, kubectl, main, objects, secret, until

ADDRESS = "127.0.0.1:8081"
STORE = (ROOT / "lab" / "platform" / "store").read_text().strip()


def journal(text, *args):
    with psycopg.connect(f"postgresql://{journals.LOGINS['operator']}:{journals.password('operator')}@127.0.0.1:5432/platform") as db:
        return db.execute(text, args).fetchall()


def known(tenant):
    return forge.Tenant.known(tenant, journal("SELECT repository FROM platform.tenants WHERE name = %s", tenant)[0][0])


def approve(repo, link, who):
    """A maintainer opens the link in the forge, and approves what is shown there."""
    path, number = urllib.parse.urlparse(link).path.strip("/").split("/pulls/")
    assert path == repo.repo, link
    until(lambda: repo.proposal(int(number))["mergeable"], "the forge to call it mergeable", 60, 0.1)
    return forge.must(repo.review(who, int(number))).json


def bring(terminal, reviewer, repo, name, spec):
    """Creates an app, or changes the one that is there, and follows it to Ready."""
    file = terminal.home / f"{name}.yaml"
    file.write_text(yaml.safe_dump({"name": name, "spec": spec}))
    there = any(a["name"] == name for a in terminal.sanad("app", "list")["items"])
    operation = terminal.sanad("app", "update" if there else "create", "--file", str(file))
    waits = until(lambda: (now := terminal.sanad("operation", "get", operation["id"]))["state"] == "AwaitingApproval" and now, "the proposal", 60)
    approve(repo, waits["reviewUrl"], reviewer)
    return terminal.sanad("operation", "get", operation["id"], "--watch", "--timeout", "5m")


def snapshot(tenant, terminal):
    """Everything of a tenant that somebody could notice."""
    apps = terminal.sanad("app", "list")["items"]
    for app in apps:
        app["health"].pop("observedAt", None)               # a new look at the same state
    kinds = "applications.sanad.internal,deployments,replicasets,pods,services,configmaps,resourcequotas,networkpolicies"
    seen = {f"{o['kind']} {o['metadata']['name']}": (o["metadata"]["uid"], o["metadata"].get("generation"), json.dumps(o.get("spec"), sort_keys=True), json.dumps(o.get("data"), sort_keys=True))
            for o in objects(kinds, "-n", tenant)}
    repo = known(tenant)
    return {"apps": apps, "objects": seen, "main": repo.main(), "proposals": [(p["number"], p["state"], p["head"]["sha"]) for p in repo.proposals()],
            "journal": [str(row) for row in journal("SELECT o.id, o.state, o.version FROM platform.operations o JOIN platform.tenants t ON t.id = o.tenant_id WHERE t.name = %s ORDER BY 1", tenant)]}


@check("the lab has two tenants with other people, and an app of team-beta is running")
def _():
    global alpha, beta, dana, mona, omar, image, before
    lab.build("sanad")
    alpha, beta = known("team-alpha"), known("team-beta")
    folder = pathlib.Path(tempfile.mkdtemp(prefix="checkpoint-", dir=ROOT / "lab" / "m2"))
    dana, mona = (lab.Terminal(name, folder, "team-alpha", ADDRESS) for name in ("dana", "mona"))
    omar, rita, lina = (lab.Terminal(name, folder, "team-beta", ADDRESS) for name in ("omar", "rita", "lina"))
    roles = {who.name: {t["name"]: t["roles"] for t in who.login()["tenants"]} for who in (dana, mona, omar, rita, lina)}
    assert roles == {"dana": {"team-alpha": ["developer"]}, "mona": {"team-alpha": ["maintainer"]}, "omar": {"team-beta": ["developer"]},
                     "rita": {"team-alpha": ["maintainer"], "team-beta": ["maintainer"]}, "lina": {"team-beta": ["maintainer"]}}, roles
    image = Image("a", like="a")
    if not any(a["name"] == "shop" and a["lifecycleState"] == "active" for a in omar.sanad("app", "list")["items"]):
        assert bring(omar, "rita", beta, "shop", lab.wanted(image))["state"] == "Ready"
    before = snapshot("team-beta", omar)
    assert before["apps"][0]["health"]["status"] == "Ready", before["apps"]
    dana.sanad("app", "list", "--tenant", "team-beta", ends=4)
    return f"the recovery store is {STORE.split(':')[0] if ':' in STORE else 'a local folder'}"


@check("Dana submits a change, and the answer gets lost: the repetition names the same operation, and there is one proposal")
def _():
    global operation, spec
    spec = lab.wanted(image, COLOUR=forge.RUN)
    there = any(a["name"] == "web" for a in dana.sanad("app", "list")["items"])
    file = dana.home / "web.yaml"
    file.write_text(yaml.safe_dump({"name": "web", "spec": spec}))
    server = lab.loses_answers(ADDRESS)
    lab.Loses.left = 1
    operation = dana.sanad("app", "update" if there else "create", "--file", str(file), SANAD_API=f"http://127.0.0.1:{server.server_port}", SANAD_TOKEN=lab.Person("dana").token())
    server.shutdown()
    keys = lab.Loses.keys
    assert len({key for key, _ in keys}) == 1 and [status for _, status in keys] == [202, 200], keys
    operation = until(lambda: (now := dana.sanad("operation", "get", operation["id"]))["state"] == "AwaitingApproval" and now, "the proposal", 60)
    stored = journal("SELECT id::text FROM platform.operations WHERE idempotency_key = %s", keys[0][0])
    head = journal("SELECT proposal_head FROM platform.operations WHERE id = %s", operation["id"])[0][0]
    assert stored == [(operation["id"],)] and [p["head"]["sha"] for p in alpha.proposals()].count(head) == 1
    return operation["nextAction"]


@check("Dana's own approval does not count, and a proposal that goes around the platform is closed")
def _():
    alpha.fetch()
    blob = alpha.local.git("hash-object", "-w", "--stdin", stdin="kind: Application\n")
    stray = alpha.local.commit(alpha.local.tree_with(alpha.local.git("rev-parse", "main^{tree}"), "apps/backdoor.yaml", blob), [alpha.local.git("rev-parse", "main")], "A way around\n", "dana", int(time.time()))
    pushed = alpha.propose(stray, "around", "dana")
    assert pushed.returncode == 0, pushed.stderr
    until(lambda: [p["state"] for p in alpha.proposals() if p["head"]["sha"] == stray] == ["closed"], "the stray proposal to be closed", 60)
    said = approve(alpha, operation["reviewUrl"], "dana")
    waits = until(lambda: (now := dana.sanad("operation", "get", operation["id"])).get("reason") == "approval_not_independent" and now, "the platform to say so", 60)
    assert not said["official"] and waits["state"] == "AwaitingApproval" and "backdoor" not in alpha.local.git("ls-tree", "-r", "--name-only", alpha.fetch())
    # Dana takes it back, as the platform asks.
    forge.must(alpha.review("dana", int(operation["reviewUrl"].rsplit("/", 1)[1]), "REQUEST_CHANGES"))
    return waits["message"]


@check("Mona approves in the forge, and the command line reports exactly this release as Ready")
def _():
    global ended, reviewed
    started = time.monotonic()
    reviewed = approve(alpha, operation["reviewUrl"], "mona")
    ended = dana.sanad("operation", "get", operation["id"], "--watch", "--timeout", "5m")
    took = time.monotonic() - started
    app = dana.sanad("app", "status", "--name", "web")
    assert ended["state"] == "Ready" and ended["requestedBy"] == "dana" and ended["reviewedBy"] == "mona", ended
    assert app["health"]["status"] == "Ready" and app["servingRelease"] == app["desiredRelease"] == ended["releaseId"] == f"rel-{operation['id']}", app
    return f"{took:.0f} s from the approval to Ready"


@check("one record ties the approval to the Pods that run")
def _():
    pods = [p for p in objects("pods", "-n", "team-alpha", "-l", "sanad.internal/app=web") if not p["metadata"].get("deletionTimestamp")]
    running = {p["metadata"]["name"]: (p["metadata"]["annotations"]["sanad.internal/release-id"], p["status"]["containerStatuses"][0]["imageID"].split("@")[1]) for p in pods}
    head, reviewer, policy, merge = journal("SELECT proposal_head, r.name, policy_version, merge_commit FROM platform.operations o JOIN platform.principals r ON r.id = o.reviewer WHERE o.id = %s", operation["id"])[0]
    with tempfile.TemporaryDirectory() as work:
        run = lambda *args: subprocess.run(["git", "-C", work, *args], capture_output=True, text=True, check=True).stdout.strip()
        run("clone", "-q", "--bare", f"{STORE}/ledger.git", "ledger.git")
        ledger = json.loads(run("-C", "ledger.git", "show", f"main:merges/team-alpha/{operation['id']}.json"))
        decision = json.loads(run("-C", "ledger.git", "show", f"main:images/{image.digest}.json"))
        lifecycle = json.loads(run("-C", "ledger.git", "show", f"main:lifecycles/team-alpha/{dana.sanad('app', 'status', '--name', 'web')['lifecycleId']}.json"))
        mirrored = run("ls-remote", f"{STORE}/mirrors/team-alpha.git", "refs/heads/main").split()[0]
    alpha.fetch()
    parents = alpha.local.git("log", "-1", "--format=%P", merge).split()
    live = json.loads(kubectl("get", "applications.sanad.internal", "web", "-n", "team-alpha", "-o", "json"))["spec"]
    argo = json.loads(kubectl("get", "applications.argoproj.io", "tenant-team-alpha", "-n", "argocd", "-o", "json"))["status"]["sync"]["revision"]
    record = {"request": {k: ended[k] for k in ("id", "requestedBy", "createdAt", "releaseId")},
              "approval": {"by": reviewed["user"]["login"], "of_commit": reviewed["commit_id"], "at": reviewed["submitted_at"], "counted_by_the_forge": reviewed["official"]},
              "merge": {"commit": merge, "parents": parents, "policy_version": policy}, "recovery_store": {"merge": ledger, "image": decision, "lifecycle": lifecycle, "main_of_the_mirror": mirrored},
              "cluster": {"synced_revision": argo, "release": live["release"]["id"], "image": live["image"], "pods": running}, "proved_at": ended["verifiedRevision"], "events": ended["events"]}
    evidence("record.json").write_text(json.dumps(record, indent=1) + "\n")
    assert reviewed["commit_id"] == head == parents[1] and reviewer == "mona" and reviewed["official"]
    assert ledger["merge_commit"] == merge == ended["mergeCommit"] == mirrored and ledger["operation"] == operation["id"], ledger
    assert decision["state"] == "approved" and lifecycle["state"] == "active"
    assert live["release"]["id"] == ended["releaseId"] and live["image"] == image.reference
    assert len(running) == 2 and set(running.values()) == {(ended["releaseId"], f"sha256:{image.digest}")}, running
    alpha.local.git("merge-base", "--is-ancestor", merge, ended["verifiedRevision"])
    return f"{reviewed['user']['login']} approved {head[:8]}, main holds it as {merge[:8]}, and {len(running)} Pods run it"


@check("team-beta is exactly as it was")
def _():
    after = snapshot("team-beta", omar)
    assert after == before, {k: (before[k], after[k]) for k in after if after[k] != before[k]}
    return f"{len(after['objects'])} objects, {len(after['proposals'])} proposals, {len(after['journal'])} operations"


if __name__ == "__main__":
    main(stop_at_failure=True)
