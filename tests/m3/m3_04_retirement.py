#!/usr/bin/env python3
"""Package 3.4: an app is removed for good, and its old specs are refused at every step.

    tests/m3/m3_04_retirement.py         # about ten minutes

Needs the lab, its services and `make controller`. The checks run the platform's processes on
this computer. An old spec can come back in four ways, and each step tries all of them: from
the tenant's sync account, from a sync of an old commit by Argo CD, as somebody's own proposal
in the forge, and with a request to the API.
"""
import collections
import contextlib
import copy
import json
import re
import threading
import time

import yaml

from common import Requests, lab
import forge
from images import Image
from lib import check, evidence, kubectl, main, run, until

APPS = "applications.sanad.internal"
EMERGENCY = ("--as=on-call", "--as-group=platform:break-glass", "--as-group=system:masters")


def cluster_app(tenant, app="web"):
    found = tenant.kubectl("get", APPS, app, "--ignore-not-found", "-o", "json")
    return json.loads(found) if found else None


def committed(tenant, operation, app="web"):
    """The merge commit of an operation, and the spec of the app in it."""
    commit = tenant.operation(operation)["mergeCommit"]
    tenant.forge.fetch()
    return commit, yaml.safe_load(tenant.forge.local.git("show", f"{commit}:apps/{app}.yaml"))


def with_release(resource, number):
    """The same spec under a release that the cluster has never seen, as a changed spec has one."""
    changed = copy.deepcopy(resource)
    changed["spec"]["release"]["id"] = f"rel-00000000-0000-4000-8000-{number:012d}"
    return changed


def as_sync(tenant, resource, *more):
    """What Argo CD does with a spec. Returns the refusal, or "" if the cluster has taken it."""
    out = run("kubectl", "--context", lab.lib.CONTEXT, "apply", "--server-side", "--force-conflicts", "--field-manager=argocd-controller",
              f"--as=system:serviceaccount:{tenant.name}:tenant-sync", *more, "-n", tenant.name, "-f", "-", stdin=json.dumps(resource), ok=False)
    return " ".join(out.stderr.split()) if out.returncode else ""


def stale_sync(tenant, commit, app="web"):
    """Argo CD carries out a sync that somebody has started for an old commit. Returns how it ended, and what it says about the app."""
    name = f"tenant-{tenant.name}"
    ask = lambda: json.loads(kubectl("get", "applications.argoproj.io", name, "-n", "argocd", "-o", "json"))
    started = time.time()
    kubectl("patch", "applications.argoproj.io", name, "-n", "argocd", "--type=merge", "-p", json.dumps({"operation": {
        "initiatedBy": {"username": "somebody"}, "sync": {"revision": commit, "syncOptions": ["ServerSideApply=true"]}, "retry": {"limit": 0}}}))

    def there():
        state = ask()["status"].get("operationState", {})
        same = state.get("operation", {}).get("initiatedBy", {}).get("username") == "somebody" and state["operation"]["sync"].get("revision") == commit
        fresh = time.strptime(state["startedAt"], "%Y-%m-%dT%H:%M:%SZ") >= time.gmtime(started - 2)
        return same and fresh and state["phase"] not in ("Running", "Terminating") and state
    state = until(there, f"Argo CD to end its sync of {commit[:12]}", 180, 0.3)
    found = [r for r in state["syncResult"].get("resources", []) if r["name"] == app and r["kind"] == "Application"]
    said = found[0].get("message", "") if found else state.get("message", "")
    with open(evidence("stale-syncs.txt"), "a") as out:
        out.write(f"{commit[:12]} {state['phase']}, {found[0]['status'] if found else 'nothing was applied'}: {said}\n")
    return state["phase"], said


def own_proposal(tenant, resource, topic, app="web"):
    """Dana pushes the old file as a proposal of their own, and the maintainer approves it by mistake. Returns its number.

    The forge has to refuse the merge of an open proposal. But the merge service closes such a proposal within a second. If
    it was faster, the forge says 404 and has not even looked at its rules. Then Dana tries it once more."""
    repo, closed = tenant.forge, []
    for attempt in range(10):
        parent = repo.fetch()
        blob = repo.local.git("hash-object", "-w", "--stdin", stdin=yaml.safe_dump(resource))
        commit = repo.local.commit(repo.local.tree_with(parent, f"apps/{app}.yaml", blob), [parent], f"Bring it back, attempt {attempt}\n", "dana", int(time.time()))
        out = repo.propose(commit, f"{topic}-{attempt}", "dana")
        assert out.returncode == 0, out.stderr
        number = int(re.search(r"/pulls/(\d+)", out.stderr)[1])
        now = until(lambda: (now := repo.proposal(number)) and (now["mergeable"] or now["state"] == "closed") and now, "the forge to call it mergeable", 60, 0.1)
        assert not now["merged"], number
        if now["state"] == "open":
            said = repo.review("mona", number)
            answers = {who: repo.merge(who, number, commit).status for who in ("dana", "mona")}
            now = repo.proposal(number)
            assert not now["merged"], answers
            if said.ok and set(answers.values()) <= {403, 405}:
                return number
            assert now["state"] == "closed" and (not said.ok or 404 in answers.values()), (said.status, answers, now["state"])
        closed.append(number)
    raise AssertionError(f"the merge service has closed all of them before anybody could try: {closed}")


def through_the_api(base, first_key, first_body):
    """Every request that could bring the old spec back. Returns the codes of the answers."""
    status, again = alpha.developer.request(alpha.path(), first_body, key=first_key)            # the first request of all, once more
    assert (status, again["id"]) == (200, operations["create"]) and again["final"], (status, again)          # its old operation, and no new one
    asks = {"change": (alpha.path("web", "changes"), {"baseRelease": base, "spec": first_body["spec"]}),
            "rollback": (alpha.path("web", "rollback"), {"baseRelease": base, "targetRelease": base})}
    status, now = alpha.developer.call("GET", alpha.path("web"))
    if status == 200 and now["desiredRelease"] != base:
        asks["rollback to it"] = (alpha.path("web", "rollback"), {"baseRelease": now["desiredRelease"], "targetRelease": base})
    codes = {}
    for what, (path, body) in asks.items():
        status, answer = alpha.developer.request(path, body)
        assert status in (404, 409, 422), (what, status, answer)
        codes[what] = answer["code"]
    return codes


# How the cluster says no: by the register, or because the app in the cluster has another life by now.
REFUSALS = ("retired", "archived", "cannot return", "lifecycle.id cannot change")


def refused(said, *words):
    return any(word in said for word in (*words, *REFUSALS[2:]))


class Replay:
    """Sends the old specs again and again, as a sync that comes too late would. It notes every answer."""

    def __init__(self, tenant, specs):
        self.tenant, self.specs, self.seen, self.taken, self.number = tenant, specs, collections.Counter(), [], 0
        self.ended, self.going, self.turn = set(), True, threading.Lock()
        self.thread = threading.Thread(target=self.work, daemon=True)
        self.thread.start()

    def work(self):
        while self.going:
            for name, spec in self.specs.items():
                with self.turn:
                    if name in self.ended or name == "active":
                        self.number += 1
                        said = as_sync(self.tenant, with_release(spec, self.number))
                        word = next((w for w in REFUSALS if w in said), said[-160:])
                        self.seen[f"{name}: {word}"] += 1
                        if not said:
                            self.taken.append((name, time.monotonic()))
                time.sleep(0.02)                        # so that somebody else gets the turn

    @contextlib.contextmanager
    def without(self, name):
        """Leaves one of the specs out, and begins when none of them is on its way any more."""
        with self.turn:
            self.ended.discard(name)
        yield
        self.ended.add(name)

    def stop(self):
        self.going = False
        self.thread.join(60)
        evidence("replay.txt").write_text("\n".join(f"{count} times {what}" for what, count in sorted(self.seen.items())) + "\n")
        return self


def every_way(step, expected):
    """Tries to bring the old app back in all four ways. Nothing may come of it."""
    before, main_before = cluster_app(alpha), alpha.forge.main()
    for name, spec in old.items():
        if step == "retired" and name == "decommissioned":
            continue                                    # a retired app admits this one, and only this one
        said = as_sync(alpha, with_release(spec, 1))
        assert refused(said, expected), (step, name, said)
    # A sync of what the cluster has already changes nothing, so nothing refuses it. During the drain that is the decommissioned spec.
    kinds = {name: stale_sync(alpha, commit) for name, commit in commits.items() if not (before and before["spec"] == old[name]["spec"])}
    assert "active" in kinds and all(phase != "Succeeded" and refused(text, expected) for phase, text in kinds.values()), (step, kinds)
    number = own_proposal(alpha, old["active"], f"back-{step}")
    codes = through_the_api(releases["active"], first_key, first_body)
    time.sleep(3)                                       # a few looks of the merge service
    assert not alpha.forge.proposal(number)["merged"] and alpha.forge.main() == main_before, "the old spec is on main"
    after = cluster_app(alpha)
    same = lambda app: app and (app["metadata"]["uid"], app["spec"])
    assert same(after) == same(before), (step, before, after)
    with open(evidence("api.txt"), "a") as out:
        out.write(f"{step}: {codes}\n")
    return codes


@check("setup: the same app in two tenants, and a second version of one of them")
def _():
    global platform, alpha, beta, operations, releases, first_key, first_body, image, asked, bystander
    platform = lab.Platform("m3_04")
    alpha, beta = platform.tenant("re-alpha"), platform.tenant("re-beta")
    platform.start()
    image = Image("web", like="a")
    operations, releases = {}, {}
    first_key, first_body = lab.uuid7(), {"name": "web", "spec": lab.wanted(image)}
    status, answer = alpha.developer.request(alpha.path(), first_body, key=first_key)
    assert status == 202, answer
    operations["create"], theirs = answer["id"], beta.create("web", image)
    alpha.approve(operations["create"]), beta.approve(theirs)
    alpha.reach(operations["create"], "Ready"), beta.reach(theirs, "Ready")
    operations["active"] = alpha.change("web", image, FIXTURE_LEVEL=2)
    alpha.approve(operations["active"])
    releases["active"] = alpha.reach(operations["active"], "Ready")["releaseId"]
    asked, bystander = Requests(beta, "web"), cluster_app(beta)


@check("retired: the workload is gone, the name stays reserved, and the old spec is refused in every way")
def _():
    global old, commits, replay, uid
    operations["decommissioned"] = alpha.decommission("web")
    alpha.approve(operations["decommissioned"])
    alpha.reach(operations["decommissioned"], "Deleted")
    left = json.loads(alpha.kubectl("get", "deployment,replicaset,pod,service,poddisruptionbudget", "-l", "sanad.internal/app=web", "-o", "json"))["items"]
    assert left == [], left
    found = {name: committed(alpha, operations[name]) for name in ("active", "decommissioned")}
    commits, old = {k: v[0] for k, v in found.items()}, {k: v[1] for k, v in found.items()}
    uid = cluster_app(alpha)["metadata"]["uid"]
    status, answer = alpha.developer.request(alpha.path(), {"name": "web", "spec": lab.wanted(image)})
    assert (status, answer["code"]) == (409, "lifecycle_conflict"), answer
    replay = Replay(alpha, old)                         # from now on without a pause
    return str(every_way("retired", "retired"))


@check("a maintainer stops waiting for an archive that Argo CD does not notice, and the next request completes it")
def _():
    alpha.pause()
    first = alpha.accepted(alpha.path("web", "archive"), {"baseRelease": alpha.app("web")["desiredRelease"], "confirmName": "web"}, alpha.remover)
    alpha.approve(first)
    alpha.merged(first)
    status, answer = lab.Person("mona").call("POST", f"/v1/operations/{first}/close", {"comment": "Argo CD stands still"})
    assert status in (200, 202), (status, answer)
    until(lambda: alpha.operation(first)["final"], "the first archive to end", 60)
    assert alpha.operation(first)["state"] != "Archived" and cluster_app(alpha), alpha.operation(first)
    alpha.pause(False)
    operations["archive"] = alpha.accepted(alpha.path("web", "archive"), {"baseRelease": alpha.app("web")["desiredRelease"], "confirmName": "web"}, alpha.remover)
    alpha.approve(operations["archive"])
    alpha.merged(operations["archive"])
    number = platform.journal.state(operations["archive"])["number"]
    return f"the first one ended as {alpha.operation(first)['state']}, {alpha.operation(first)['reason']}; the forge merged proposal {number} without a change"


@check("during the drain: a late create brings the app back, the merge service is killed twice, and the app is still gone at the end")
def _():
    until(lambda: registered() == "web:archived", "the register to say archived", 120, 0.1)
    record = run("git", "-C", platform.journal.store / "ledger.git", "show", f"main:lifecycles/{alpha.name}/{life()}.json")
    assert json.loads(record)["state"] == "archived", "the register was changed before the ledger"
    replay.ended.add("decommissioned")
    codes = every_way("archived", "archived")
    platform.merge_service.stop(kill=True)              # in the middle of the drain
    assert alpha.operation(operations["archive"])["state"] == "Progressing"
    late = late_create()
    assert late != uid
    began = time.monotonic()
    platform.merge_service.start()                      # it cannot know how far the other one was, so the drain begins again
    gone = lambda: cluster_app(alpha) is None
    until(gone, "the merge service to delete it", 150, 0.05)
    took = time.monotonic() - began
    platform.merge_service.stop(kill=True)              # just after the deletion
    platform.merge_service.start()
    assert took > 60, f"only {took:.0f} s after the merge service had begun again"
    ended = alpha.reach(operations["archive"], "Archived")
    proof = [e for *_, e in alpha.trail(operations["archive"]) if e and "app_uid" in e][-1]
    assert set(proof) >= {"argo_revision", "app_uid", "ledger_commit"}, proof
    assert cluster_app(alpha) is None
    # Whoever has deleted the late app was killed before it could write that down. Then the evidence names the app that the journal knows.
    assert proof["app_uid"] in (uid, late), (proof, uid, late)
    return f"the late app was deleted {took:.0f} s after the second merge service had started; {codes}; evidence {proof}"


@check("archived: the old spec is refused in every way, and nobody can roll back to it")
def _():
    return str(every_way("archived", "archived"))


@check("the name is used again: the new app has its own life, and the old spec is refused in every way")
def _():
    operations["reborn"] = alpha.create("web", image, FIXTURE_LEVEL=7)
    alpha.approve(operations["reborn"])
    alpha.reach(operations["reborn"], "Ready")
    new = cluster_app(alpha)
    assert new["metadata"]["uid"] != uid and new["spec"]["lifecycle"]["id"] != old["active"]["spec"]["lifecycle"]["id"]
    codes = every_way("reused", "archived")
    history = {r["id"]: r["rollbackEligible"] for r in alpha.developer.call("GET", alpha.path("web", "releases"))[1]["items"]}
    assert releases["active"] in history and not any(history.values()), history
    alpha.health("web", "Ready")
    pods = alpha.pods("web")
    assert pods and all({"name": "FIXTURE_LEVEL", "value": "7"} in p["spec"]["containers"][0]["env"] for p in pods)
    return str(codes)


@check("the old specs were sent without a pause through all of it, and the cluster has never taken one")
def _():
    replay.stop()
    assert replay.taken == [], replay.taken
    total = sum(replay.seen.values())
    # While the app is still in the cluster, the resource definition refuses first. Then it is the register, and in the end the new life.
    assert total > 100 and all(any(word in k for k in replay.seen) for word in ("cannot return", "archived", "lifecycle.id cannot change")), replay.seen
    assert all(k.split(": ")[1] in REFUSALS for k in replay.seen), replay.seen
    return f"{total} times: {dict(replay.seen)}"


@check("the app with the same name in the other tenant has noticed nothing")
def _():
    asked.stop()
    answers, now = asked.since(), cluster_app(beta)
    assert set(answers) == {"a"} and (now["metadata"]["uid"], now["spec"]) == (bystander["metadata"]["uid"], bystander["spec"]), answers
    return f"{answers['a']} requests"


def life():
    return old["active"]["spec"]["lifecycle"]["id"]


def registered():
    """What admission reads about the old app."""
    return json.loads(alpha.kubectl("get", "configmap", "app-lifecycles", "-o", "json"))["data"].get(life())


def late_create():
    """A create that admission has let through before the archive arrives only now. Returns the UID of the app that it brings back.

    Such a request is on its way for a moment only, and no test can hold it there. So admission
    sees the old register once more. The merge service must be down for that, because it corrects
    the register in every look.
    """
    register = lambda state: alpha.kubectl("patch", "configmap", "app-lifecycles", "--type=merge", "-p", json.dumps({"data": {life(): f"web:{state}"}}))
    with replay.without("decommissioned"):
        kubectl("delete", APPS, "web", "-n", alpha.name, "--wait=true", *EMERGENCY)
        register("retired")
        until(lambda: as_sync(alpha, with_release(old["decommissioned"], 2)) == "", "the late create to arrive", 30, 0.1)
        register("archived")
        until(lambda: "archived" in as_sync(alpha, with_release(old["decommissioned"], 3), "--dry-run=server"), "admission to see the archive again", 30, 0.1)
    return cluster_app(alpha)["metadata"]["uid"]


if __name__ == "__main__":
    main()
