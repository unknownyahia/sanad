#!/usr/bin/env python3
"""Package 2.7: the status observer, with real apps that Argo CD and the controller bring up.

    tests/m2/m2_07_status_observer.py            # needs `make lab` and `make services`, about 15 minutes

All five processes of the platform take part. Requests go to the API, a maintainer approves
them in the forge, and the observer has to find out by itself what becomes of them.
"""
import json
import os
import signal
import threading
import time

import yaml

import lab                                      # first: it makes the helpers of M0 importable
import images
from lab import forge, journals, until
from lib import CONTEXT, check, evidence, kubectl, main, run, secret


def new(name, **options):
    """A new signed image of the test service that can run."""
    return images.Image(name, like="a", **options)


def moves(tenant, operation):
    """The states that an operation went through, without the events that only give a reason."""
    return [to for before, to, _, _ in tenant.trail(operation) if before != to]


def proof(tenant, operation, state):
    """The evidence of the last step into a state."""
    return [found for before, to, _, found in tenant.trail(operation) if to == state and before != to][-1]


def register(tenant, operation, decision):
    """Writes into the lifecycle register, which is otherwise the merge service's work."""
    kubectl("patch", "configmap", "app-lifecycles", "-n", tenant.name, "--type=merge", "-p", json.dumps({"data": {f"lc-{operation}": decision}}))


def window(seconds):
    """How long a merged release has time to become ready."""
    platform.operator("UPDATE platform.platform_state SET rollout_window = make_interval(secs => %s)", seconds)


@check("a request goes all the way to Ready, and its record ties the approval to the Pods that run")
def _():
    global platform, alpha, beta
    run("make", "fixture")
    for version in "ab":
        run("docker", "push", "-q", f"localhost:5001/approved/fixture:{version}")
    platform = lab.Platform("m2_07")
    alpha, beta = platform.tenant("so-alpha"), platform.tenant("so-beta")
    platform.start()
    first = alpha.create("web", new("web-1"))
    alpha.approve(first)
    started = time.monotonic()
    op = alpha.reach(first, "Ready")
    took = time.monotonic() - started
    assert moves(alpha, first) == ["Accepted", "PreparingChange", "AwaitingApproval", "Merging", "Approved", "Syncing", "Progressing", "Ready"], moves(alpha, first)
    found, merged = proof(alpha, first, "Ready"), op["mergeCommit"]
    app = json.loads(alpha.kubectl("get", "applications.sanad.internal", "web", "-o", "json"))
    sets = [s for s in lab.lib.objects("replicasets", "-n", alpha.name) if s["metadata"]["uid"] == found["replica_set_uid"]]
    pods = [p for p in alpha.pods("web") if p["metadata"]["ownerReferences"][0]["uid"] == found["replica_set_uid"]]
    assert found["app_uid"] == app["metadata"]["uid"] and len(sets) == 1 and len(pods) == found["replicas"] == 2, found
    assert {p["metadata"]["annotations"]["sanad.internal/release-id"] for p in pods} == {op["releaseId"]}
    assert op["verifiedRevision"] == found["argo_revision"] and op["reviewedBy"] == "mona", op
    alpha.forge.fetch()
    alpha.forge.local.git("merge-base", "--is-ancestor", merged, found["argo_revision"])
    health = alpha.health("web", "Ready")
    assert health["servingRelease"] == health["desiredRelease"] == op["releaseId"] and health["health"]["replicas"] == {"desired": 2, "available": 2}, health
    return f"{took:.0f} s from the approval to Ready"


@check("one refused app beside a healthy one: each operation reports its own state and reason")
def _():
    global refused_first
    alpha.pause()                                       # so that both changes reach Argo CD together
    refused, healthy = alpha.create("refused", new("refused")), alpha.change("web", new("web-2"))
    refused_first = refused                             # it names the life of the app
    alpha.approve(refused, healthy)
    alpha.merged(refused, healthy)
    platform.merge_service.stop()                       # it would put the register right again
    register(alpha, refused, "refused:retired")
    alpha.pause(False)
    ready = alpha.reach(healthy, "Ready")
    waits = alpha.reach(refused, "Blocked", "sync_denied")
    one, other = alpha.health("web", "Ready"), alpha.health("refused", "Blocked", "sync_denied")
    assert "servingRelease" not in other and one["servingRelease"] == ready["releaseId"], (one, other)
    assert "retired and does not admit" in proof(alpha, refused, "Blocked")["detail"], proof(alpha, refused, "Blocked")
    time.sleep(35)                                      # Argo CD tries again meanwhile, and loses its last result each time
    assert alpha.operation(refused)["reason"] == "sync_denied" and moves(alpha, refused)[-1] == "Blocked" and moves(alpha, refused).count("Blocked") == 1, moves(alpha, refused)
    platform.merge_service.start()                      # it compares the register with the ledger, and Argo CD tries again
    alpha.reach(refused, "Ready")
    return f"{waits['message']} {waits['nextAction']}"


@check("a refused change of an app that runs already: the other apps still get their releases, and the last release goes on serving")
def _():
    # Argo CD could notice this refusal while it compares, and then it would leave the whole tenant as it is.
    before = alpha.app("refused")["servingRelease"]
    alpha.pause()
    refused, healthy = alpha.change("refused", new("refused-2")), alpha.change("web", new("web-3"))
    alpha.approve(refused, healthy)
    alpha.merged(refused, healthy)
    platform.merge_service.stop()
    register(alpha, refused_first, "refused:retired")
    alpha.pause(False)
    ready = alpha.reach(healthy, "Ready")
    alpha.reach(refused, "Blocked", "sync_denied")
    assert alpha.app("web")["servingRelease"] == ready["releaseId"] and alpha.app("refused")["servingRelease"] == before, alpha.app("refused")
    assert "retired and does not admit" in proof(alpha, refused, "Blocked")["detail"], proof(alpha, refused, "Blocked")
    platform.merge_service.start()                      # it compares the register with the ledger
    alpha.reach(refused, "Ready")


@check("no room, a missing image and a crash: each has its own reason, and the last release goes on serving")
def _():
    failures = []

    def alone(case, tenant):
        try:
            case(tenant)
        except Exception as exc:
            failures.append(f"{case.__name__}: {type(exc).__name__}: {exc}")
    cases = [threading.Thread(target=alone, args=(case, platform.tenant(name))) for case, name in
             ((no_room, "so-gamma"), (no_image, "so-delta"), (crash, "so-epsilon"))]
    [c.start() for c in cases]
    [c.join() for c in cases]
    assert not failures, "; ".join(failures)


def no_room(gamma):
    gamma.room(1)
    operation = gamma.create("web", new("room"))
    gamma.approve(operation)
    gamma.reach(operation, "Blocked", "quota_exceeded")
    assert "exceeded quota: tenant-quota" in proof(gamma, operation, "Blocked")["detail"]
    until(lambda: gamma.health("web", "Blocked", "quota_exceeded")["health"]["replicas"] == {"desired": 2, "available": 1}, "the one Pod that fits", 60, 0.5)
    gamma.room(30, touch=False)
    gamma.reach(operation, "Ready", timeout=1100)       # by itself, as soon as Kubernetes tries again. It waits up to 1000 s


def no_image(delta):
    image = new("gone")
    operation = delta.create("web", image)
    delta.pause()                                       # so that the workers cannot have the image yet
    delta.approve(operation)
    delta.merged(operation)
    image.lose()
    delta.pause(False)
    delta.reach(operation, "Blocked", "image_pull_failed")
    image.find()
    delta.reach(operation, "Ready")


def crash(epsilon):
    good = epsilon.create("web", new("good"))
    epsilon.approve(good)
    epsilon.reach(good, "Ready")
    image = new("bad")
    bad = epsilon.change("web", image, PORT="no number")
    epsilon.approve(bad)
    epsilon.reach(bad, "Blocked", "not_healthy")
    found = epsilon.health("web", "Blocked", "not_healthy")
    assert found["servingRelease"] == f"rel-{good}" and found["desiredRelease"] == f"rel-{bad}", found
    status, answer = epsilon.developer.request(epsilon.path("web", "changes"), {"baseRelease": found["desiredRelease"], "spec": lab.wanted(image)})
    assert (status, answer["code"]) == (409, "app_operation_in_progress"), (status, answer)
    # A maintainer gives up on it. Then the app is free for a better release.
    status, answer = lab.Person("mona").call("POST", f"/v1/operations/{bad}/close", {"comment": "It cannot start with this port."})
    assert status == 202, (status, answer)
    ended = epsilon.reach(bad, "Degraded", "closed_by_maintainer")
    trail = proof(epsilon, bad, "Degraded")
    assert trail["workload"]["pods"].get(f"rel-{good}", {}).get("Ready") == 2 and trail["argo_result"]["status"] == "Synced", trail
    found = epsilon.health("web", "Degraded", "not_healthy")
    assert found["servingRelease"] == f"rel-{good}" and ended["final"], found
    better = epsilon.change("web", image)
    epsilon.approve(better)
    epsilon.reach(better, "Ready")
    assert epsilon.health("web", "Ready")["servingRelease"] == f"rel-{better}"


@check("the deadline closes a release that never arrived as Failed, and one that did as Degraded, but only with proof")
def _():
    window(60)
    try:
        beta.room(1)
        partly = beta.create("partly", new("partly"))
        beta.approve(partly)
        beta.reach(partly, "Blocked", "quota_exceeded")
        beta.pause()
        never = beta.create("never", new("never"))
        beta.approve(never)
        beta.merged(never)
        platform.merge_service.stop()                   # it would put the register right again
        register(beta, never, "never:retired")
        # Argo CD stands still, so nobody can prove anything. A deadline that passes now closes nothing.
        for operation in (never, partly):
            beta.reach(operation, "ObservationUnknown", "observation_stale", 60)
        deadline = platform.operator("SELECT max(deadline_at) FROM platform.operations WHERE id = ANY (%s::uuid[])", [never, partly])[0][0]
        until(lambda: platform.operator("SELECT now() > %s + interval '5 seconds'", deadline)[0][0], "the deadline to pass", 90, 0.5)
        assert [beta.operation(op)["state"] for op in (never, partly)] == ["ObservationUnknown"] * 2
        beta.pause(False)
        beta.reach(never, "Failed", "rollout_deadline")
        beta.reach(partly, "Degraded", "rollout_deadline")
    finally:
        window(900)
        platform.merge_service.start()
    one, other = proof(beta, never, "Failed"), proof(beta, partly, "Degraded")
    assert one["argo_result"]["status"] == "OutOfSync" and one["workload"] == {"deployment": None, "pods": {}}, one
    assert other["argo_result"]["status"] == "Synced" and other["workload"]["deployment"]["release"] == f"rel-{partly}", other
    beta.room(30)
    # What was approved stays in force. So both apps become healthy when the cause is gone, and the history stays as it was.
    # Kubernetes waits twice as long after every refused Pod, by now more than a minute.
    beta.health("partly", "Ready", timeout=300)
    beta.health("never", "Ready", timeout=120)
    assert beta.operation(never)["state"] == "Failed" and beta.operation(partly)["state"] == "Degraded"


@check("a request that nobody approves in time is closed, and so is its proposal")
def _():
    operation = beta.create("ignored", new("ignored"))
    number = beta.reach(operation, "AwaitingApproval") and platform.journal.state(operation)["number"]
    with lab.owner(platform.journal) as db:
        db.execute("UPDATE platform.operations SET deadline_at = now() WHERE id = %s", [operation])
    ended = beta.reach(operation, "Cancelled", "review_expired")
    until(lambda: beta.forge.proposal(number)["state"] == "closed", "the proposal to be closed", 30, 0.2)
    return ended["message"]


@check("Argo CD stands still: after 30 seconds every app is Unknown, and its last health is still shown")
def _():
    alpha.pause()
    started = time.monotonic()
    found = alpha.health("web", "Unknown", "observation_stale", 60)
    took = time.monotonic() - started
    assert found["health"]["lastKnown"] == "Ready" and found["servingRelease"] == found["desiredRelease"] and found["health"]["replicas"]["available"] == 2, found
    alpha.pause(False)
    alpha.health("web", "Ready")
    return f"{took:.0f} s"


@check("the observer is away: the API reports Unknown by itself, and a new observer goes on")
def _():
    platform.observer.stop(kill=True)
    operation = alpha.change("web", new("web-3"))
    alpha.approve(operation)
    found = alpha.health("web", "Unknown", "observation_stale", 60)
    assert found["health"]["lastKnown"] == "Ready" and "servingRelease" not in found, found
    assert alpha.operation(operation)["state"] in ("Approved", "Syncing")
    platform.observer.start()
    alpha.reach(operation, "Ready")


@check("the cluster cannot be reached: the operations say so after 30 seconds, and go on afterwards")
def _():
    alpha.pause()
    operation = alpha.change("web", new("web-4"))
    alpha.approve(operation)
    alpha.reach(operation, "Syncing")
    platform.observer.stop()
    platform.observer.start(kubernetes="https://127.0.0.1:9")
    alpha.reach(operation, "ObservationUnknown", "observation_stale", 60)
    assert "last_seen" in proof(alpha, operation, "ObservationUnknown")
    platform.observer.stop()
    alpha.pause(False)
    platform.observer.start(kubernetes=platform.kubernetes["kubernetes"])
    alpha.reach(operation, "Ready")


@check("the forge is away: nothing that runs is called unhealthy, and everything is Ready again afterwards")
def _():
    seen = []
    run("docker", "stop", "sanad-forge")
    try:
        end = time.monotonic() + 60
        while time.monotonic() < end:
            seen.append(json.dumps(alpha.app("web")["health"], sort_keys=True))
            time.sleep(1)
    finally:
        run("docker", "start", "sanad-forge")
    until(lambda: forge.api(forge.OPERATOR, "GET", "/version").ok, "the forge", 60)
    states = {(h["status"], h.get("reason"), h.get("lastKnown")) for h in map(json.loads, seen)}
    assert states <= {("Ready", None, None), ("Unknown", "observation_stale", "Ready")}, states
    alpha.health("web", "Ready", timeout=90)
    return ", ".join(sorted(f"{status} {reason or ''}".strip() for status, reason, _ in states))


@check("the image of a running app is revoked: the app stays Ready and says why it cannot grow")
def _():
    image = beta.app("partly")
    digest = platform.operator("SELECT right(spec ->> 'image', 64) FROM platform.operations WHERE release_id = %s", image["desiredRelease"])[0][0]
    decide = lambda value: kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p", json.dumps({"data": {digest: value}}))
    decide("revoked")
    try:
        found = beta.health("partly", "Ready", "image_revoked")
        victim = beta.pods("partly")[0]["metadata"]["name"]
        beta.kubectl("delete", "pod", victim, "--wait=false")
        lost = beta.health("partly", "Degraded", "image_revoked")
        assert lost["servingRelease"] == found["desiredRelease"] and lost["health"]["replicas"] == {"desired": 2, "available": 1}, lost
    finally:
        decide("approved")
    beta.health("partly", "Ready", timeout=120)


@check("an administrator replaces a release on main: the operation ends as Superseded, and main can be put back")
def _():
    before = beta.app("partly")["desiredRelease"]
    beta.room(4)                                        # the four Pods of the two apps, and no new one
    operation = beta.change("partly", new("replaced"))
    beta.approve(operation)
    beta.reach(operation, "Blocked", "quota_exceeded")
    merged = beta.operation(operation)["mergeCommit"]
    protection = f"/repos/{beta.forge.repo}/branch_protections"
    beta.forge.fetch()
    app = yaml.safe_load(beta.forge.local.git("show", f"{merged}:apps/partly.yaml"))
    app["spec"]["release"]["id"] = f"rel-{lab.uuid7()}"
    forge.must(forge.api(forge.OPERATOR, "DELETE", protection + "/%7Bmain%7D"))
    stranger = beta.forge.new_commit("partly", json.dumps(app), parent=merged, message="An emergency\n")
    beta.forge.push(forge.OPERATOR, f"{stranger}:refs/heads/main")
    beta.reach(operation, "Superseded", "replaced_by_admin_change")
    assert proof(beta, operation, "Superseded")["replaced_by"] == stranger
    found = beta.health("partly", "Degraded", "outside_change")
    assert found["servingRelease"] == before, found
    back = beta.forge.local.commit(beta.forge.local.git("rev-parse", merged + "^{tree}"), [stranger], "Put main back\n", forge.OPERATOR, int(time.time()))
    beta.forge.push(forge.OPERATOR, f"{back}:refs/heads/main")
    forge.must(forge.api(forge.OPERATOR, "POST", protection, forge.rule(["mona", "rita"])))
    beta.room(30)
    assert beta.health("partly", "Ready", timeout=120)["servingRelease"] == f"rel-{operation}"


@check("a removal is Deleted only when nothing is left, and until then it says what is in the way")
def _():
    victim = alpha.pods("refused")[0]["metadata"]["name"]
    alpha.kubectl("patch", "pod", victim, "--type=merge", "-p", '{"metadata": {"finalizers": ["sanad.internal/test-holds-it"]}}')
    operation = alpha.decommission("refused")
    alpha.approve(operation)
    alpha.reach(operation, "Progressing")
    alpha.reach(operation, "Blocked", "cleanup_incomplete", 240)
    found = proof(alpha, operation, "Blocked")["detail"]
    assert victim in found and "Service" not in found, found
    alpha.health("refused", "Blocked", "cleanup_incomplete")
    alpha.kubectl("patch", "pod", victim, "--type=json", "-p", '[{"op": "remove", "path": "/metadata/finalizers"}]')
    ended = alpha.reach(operation, "Deleted")
    everything = json.loads(alpha.kubectl("get", "deployments,replicasets,pods,services,endpointslices,horizontalpodautoscalers,poddisruptionbudgets", "-l", "sanad.internal/app=refused", "-o", "json"))["items"]
    assert not everything, [o["metadata"]["name"] for o in everything]
    record = proof(alpha, operation, "Deleted")
    ledger = platform.journal.store / "ledger.git"
    kept = json.loads(run("git", "-C", ledger, "show", f"{record['ledger_commit']}:lifecycles/{alpha.name}/{alpha.app('refused')['lifecycleId']}.json"))
    assert kept["state"] == "retired" and ended["verifiedRevision"] == record["argo_revision"], (kept, record)
    assert alpha.health("refused", "Deleted")["lifecycleState"] == "retired"
    return found


@check("two observers, killed and frozen again and again: every operation takes each step once")
def _():
    rounds, stop = [], threading.Event()
    other = platform.new_observer("-2").start()

    def trouble():
        while not stop.is_set():
            platform.observer.stop(kill=True)
            platform.observer.start()
            time.sleep(1.5)
            os.killpg(other.process.pid, signal.SIGSTOP)
            time.sleep(2.5)
            os.killpg(other.process.pid, signal.SIGCONT)
            time.sleep(0.5)
            rounds.append(1)
    storm = threading.Thread(target=trouble)
    storm.start()
    try:
        operations = [(t, t.change(app, new(f"storm-{n}"))) for n, (t, app) in enumerate([(alpha, "web"), (beta, "partly"), (beta, "never")])]
        for t, operation in operations:
            t.approve(operation)
        for t, operation in operations:
            t.reach(operation, "Ready")
    finally:
        stop.set()
        storm.join()
        other.stop()
    for t, operation in operations:
        steps = moves(t, operation)                     # the merge service can need several attempts until here
        steps = [s for s in steps[steps.index("Approved"):] if s != "ObservationUnknown"]
        assert steps == ["Approved", "Syncing", "Progressing", "Ready"], steps
    return f"{len(rounds)} rounds"


@check("the observer's accounts can read, and nothing else")
def _():
    who = "--as=system:serviceaccount:platform-system:status-observer"
    for verb, what, where in (("patch", "applications.sanad.internal", alpha.name), ("delete", "pods", alpha.name), ("create", "deployments", alpha.name),
                              ("patch", "configmaps/image-decisions", "platform-system"), ("get", "secrets", alpha.name), ("patch", "applications.argoproj.io", "argocd"),
                              ("get", "secrets", "argocd")):
        said = run("kubectl", "--context", CONTEXT, "auth", "can-i", verb, what, "-n", where, who, ok=False).stdout.strip()
        assert said == "no", f"{verb} {what} in {where}: {said}"
    pushed = alpha.forge.push("status-observer", f"{alpha.forge.fetch()}:refs/heads/stranger", check=False)
    assert pushed.returncode != 0, "it can push"


@check("no log holds a token or a password, and no process crashed")
def _():
    platform.observer.stop()
    text = "".join(file.read_text() for file in lab.lib.EVIDENCE.glob("*.log"))
    tokens = [forge.key(f"{name}.token") for name in ("merge-service", "status-observer", "git-worker", "guest")]
    tokens += [secret("cluster/status-observer"), secret("cluster/merge-service"), *(journals.password(who) for who in journals.LOGINS)]
    assert not any(token in text for token in tokens) and "Bearer " not in text and "Basic " not in text, "a secret is in a log"
    assert "panic" not in text and "goroutine" not in text
    trails = {str(op): [[a, b, c, str(at)] for a, b, c, at in platform.operator("""SELECT from_state, to_state, reason, occurred_at FROM platform.operation_events
        WHERE operation_id = %s ORDER BY sequence""", op)] for op, in platform.operator("SELECT id FROM platform.operations ORDER BY created_at")}
    evidence("trails.json").write_text(json.dumps(trails, indent=1) + "\n")
    return f"{text.count(chr(10))} lines"


if __name__ == "__main__":
    main()
