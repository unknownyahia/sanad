#!/usr/bin/env python3
"""Tests the Kubernetes contracts on a real cluster.

    kubectl apply -f deploy/base/application-crd.yaml
    kubectl apply -f deploy/base/platform.yaml -f deploy/base/admission.yaml
    python3 contracts/tests/test_kubernetes.py

Uses the current kubectl context, or the one named in the variable CONTEXT, and only if
its name starts with "kind-". The check of Argo CD's own account also needs Argo CD and
deploy/base/argocd.yaml, and is skipped without them. The script creates two
tenant namespaces and deletes them at the end.

A policy keeps the Pods of these two tenants off the nodes. The script marks them Ready
itself, so no image is pulled. If the application controller runs in the cluster
(`make controller`), it does its own work here, and the script checks what it reports.
Otherwise a stand-in in this script plays its part.
"""
import copy
import datetime
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import time

import yaml

import reference as ref

ROOT = pathlib.Path(__file__).resolve().parents[2] / "deploy" / "base"
RUN = format(int(time.time()) % 1000000, "06d")
A, B = f"contract-a-{RUN}", f"contract-b-{RUN}"
SYNC = "system:serviceaccount:{}:tenant-sync"
CONTROLLER = "system:serviceaccount:platform-system:application-controller"
MERGE = "system:serviceaccount:platform-system:merge-service"
APPS = f"applications.{ref.GROUP}"
CONTEXT = os.environ.get("CONTEXT")
DEPLOYED = False                        # whether the real controller takes part; found out at the start
CHECKS, results = [], []


class Refused(Exception):
    pass


def kubectl(*args, stdin=None, user=None, config=None):
    where = ["--kubeconfig", config] if config else ["--context", CONTEXT] if CONTEXT else []
    cmd = ["kubectl", *where, *(["--as", user] if user else []), *args]
    out = subprocess.run(cmd, input=json.dumps(stdin) if isinstance(stdin, (dict, list)) else stdin,
                         capture_output=True, text=True)
    if out.returncode:
        raise Refused(out.stderr.strip())
    return out.stdout


def get(kind, name=None, ns=A, selector=None):
    args = ["get", kind, "-n", ns, "-o", "json"] + ([name] if name else []) + (["-l", selector] if selector else [])
    return json.loads(kubectl(*args))


def apply(obj, user=None, manager="argocd-controller", dry=False, force=True, config=None):
    args = ["apply", "--server-side", f"--field-manager={manager}", "-f", "-", "-o", "json"]
    args += ["--force-conflicts"] if force else []
    args += ["--dry-run=server"] if dry else []
    args += ["--validate=false"] if config else []      # show the server's own answer
    return json.loads(kubectl(*args, stdin=obj, user=user, config=config))


def refused(fn, *words):
    try:
        fn()
    except Refused as exc:
        text = str(exc)
        assert all(w in text for w in words), f"refused for another reason: {text[:300]}"
        return text
    raise AssertionError(f"the cluster accepted it; expected {' / '.join(words)}")


def until(fn, what, timeout=30):
    """Waits for fn() to return a true value without raising."""
    end, last = time.time() + timeout, None
    while time.time() < end:
        try:
            last = fn()
            if last:
                return last
        except (Refused, AssertionError, KeyError) as exc:      # KeyError: a field is not there yet
            last = exc
        time.sleep(0.2)
    raise AssertionError(f"timed out waiting for {what}: {str(last)[:200]}")


def check(name):
    def wrap(fn):
        CHECKS.append((name, fn))
        return fn
    return wrap


def app(fixture="a-first", ns=A, name=None, life=None, release=None, **spec):
    obj = ref.load(fixture)
    obj["metadata"].update(namespace=ns, name=name or obj["metadata"]["name"])
    obj["spec"]["lifecycle"]["id"] = life or obj["spec"]["lifecycle"]["id"]
    obj["spec"]["release"]["id"] = release or obj["spec"]["release"]["id"]
    obj["spec"].update(copy.deepcopy(spec))
    return obj


def ident(prefix, n):
    return f"{prefix}-00000000-0000-4000-8000-{n:012d}"


def register(life, value, ns=A):
    """What the merge service does after it appends the decision to the ledger."""
    kubectl("patch", "configmap", "app-lifecycles", "-n", ns, "--type=merge", "-p",
            json.dumps({"data": {life: value}}), user=MERGE)


def decide(digit, value):
    """What the merge service does after a signature check, or after the operator revokes.
    The fixtures use digests that repeat one digit. None removes the entry again."""
    kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p",
            json.dumps({"data": {digit * 64: value}}), user=MERGE)


def sync(obj, dry=False):
    return apply(obj, user=SYNC.format(obj["metadata"]["namespace"]), dry=dry)


def admitted(obj):
    """Waits until admission has seen the register. This is the drain probe, inverted."""
    return until(lambda: sync(obj, dry=True), "admission to accept the spec")


def denied(obj, *words):
    return until(lambda: refused(lambda: sync(obj, dry=True), *words), "admission to refuse the spec")


# --- resource definition ---------------------------------------------------
@check("the resource definition accepts every fixture and refuses unsafe specs")
def _():
    for n, name in enumerate(ref.names()):
        obj = app(name, name=f"shape-{n}", life=ident("lc", 100 + n))
        register(ident("lc", 100 + n), f"shape-{n}:active")
        admitted(obj)
    good = ref.load("a-first")["spec"]
    bad = {
        "tag instead of digest": {"image": "localhost:5001/approved/demo:latest"},
        "no room to replace a replica": {"disruption": {"minAvailable": 3}},
        "auto mode without a maximum": {"scaling": {"mode": "auto", "minReplicas": 2, "targetCPUUtilization": 65}},
        "minimum above maximum": {"scaling": {"mode": "auto", "minReplicas": 5, "maxReplicas": 2, "targetCPUUtilization": 65}},
        "request above limit": {"resources": {"requests": {"cpu": "900m", "memory": "128Mi"}, "limits": good["resources"]["limits"]}},
        "amount not in normal form": {"resources": {"requests": {"cpu": "1", "memory": "128Mi"}, "limits": {"cpu": "2", "memory": "256Mi"}}},
        "lower-case configuration key": {"config": {"nonSecret": {"log_level": "info"}, "secretRefs": []}},
        "two secrets for one variable": {"config": {"nonSecret": {}, "secretRefs": [{"env": "TOKEN", "secret": name, "key": "token"} for name in ("one", "two")]}},
        "privileged port": {"port": 80},
        "public exposure": {"exposure": "public"},
    }
    register(ident("lc", 200), "shape:active")
    admitted(app(name="shape", life=ident("lc", 200)))
    for spec in bad.values():
        refused(lambda: sync(app(name="shape", life=ident("lc", 200), **spec), dry=True), "is invalid")
    return f"{len(ref.names())} accepted, {len(bad)} refused"


@check("a changed spec needs a new release ID, and neither the lifecycle ID nor a decommission can be undone")
def _():
    life = ident("lc", 1)
    register(life, "payments-demo:active")
    first = app("a-first")
    admitted(first)
    sync(first)
    changed = app("b", release=first["spec"]["release"]["id"])
    refused(lambda: sync(changed, dry=True), "every changed spec needs a new release.id")
    register(ident("lc", 2), "payments-demo:active")
    refused(lambda: sync(app("b", life=ident("lc", 2)), dry=True), "lifecycle.id cannot change")


@check("the variables in the cluster are the ones in Git: the last one can go, and a foreign one does not stay")
def _():
    def release(n, secrets=(), **variables):                              # in B, because later checks count the Pods in A
        return app(ns=B, name="variables", life=ident("lc", 5), release=ident("rel", n), config={"nonSecret": variables, "secretRefs": list(secrets)})
    register(ident("lc", 5), "variables:active", B)
    admitted(release(50, LOG_LEVEL="info"))
    sync(release(50, LOG_LEVEL="info"))
    assert sync(release(51))["spec"]["config"]["nonSecret"] == {}
    emergency = ["apply", "--server-side", "--field-manager=operator", "--force-conflicts", "--as-group=system:masters", "--as-group=platform:break-glass", "-f", "-"]
    kubectl(*emergency, stdin=release(52, DEBUG="1"), user="operator")
    assert get(APPS, "variables", B)["spec"]["config"]["nonSecret"] == {"DEBUG": "1"}
    assert sync(release(53, LOG_LEVEL="info"))["spec"]["config"]["nonSecret"] == {"LOG_LEVEL": "info"}
    token = {"env": "TOKEN", "secret": "one", "key": "token"}
    assert sync(release(54, [token]))["spec"]["config"]["secretRefs"] == [token]
    assert sync(release(55))["spec"]["config"]["secretRefs"] == []


# --- who may write, and which lifecycle --------------------------------------
@check("only the tenant's sync account can change a spec")
def _():
    b = app("b")
    refused(lambda: apply(b, dry=True), "only this tenant's sync account")                       # cluster admin
    refused(lambda: apply(b, user=SYNC.format(B), dry=True), "forbidden")                         # the other tenant
    refused(lambda: apply(b, user=CONTROLLER, dry=True), "forbidden")
    refused(lambda: apply(b, user="system:serviceaccount:platform-system:status-observer", dry=True), "forbidden")
    sync(b, dry=True)


@check("admission needs a registered, matching lifecycle and refuses when the register is missing")
def _():
    denied(app(name="ghost", life=ident("lc", 301)), "unregistered")
    register(ident("lc", 302), "first-name:active")
    denied(app(name="second-name", life=ident("lc", 302)), "does not admit")
    refused(lambda: sync(app(ns=B, life=ident("lc", 1)), dry=True), "unregistered")                # the other tenant
    saved = get("configmap", "app-lifecycles", ns=B)
    kubectl("delete", "configmap", "app-lifecycles", "-n", B)
    try:
        until(lambda: refused(lambda: sync(app(ns=B), dry=True), "no params found"), "refusal without a register")
    finally:
        kubectl("create", "-n", B, "-f", "-", stdin={"apiVersion": "v1", "kind": "ConfigMap",
                                                       "metadata": {"name": "app-lifecycles"}, "data": saved.get("data") or {}})


@check("the sync account can write Applications in its own namespace and nothing else")
def _():
    def can(verb, what, ns=A):
        try:
            return kubectl("auth", "can-i", verb, what, "-n", ns, user=SYNC.format(A)).strip() == "yes"
        except Refused:
            return False
    assert can("patch", APPS) and can("create", APPS)
    for verb, what in (("get", "secrets"), ("create", "roles.rbac.authorization.k8s.io"), ("delete", APPS),
                       ("create", "deployments.apps"), ("patch", "services"), ("create", "pods"),
                       ("patch", "configmaps"), ("create", "namespaces"), ("create", "clusterroles.rbac.authorization.k8s.io")):
        assert not can(verb, what), f"it can {verb} {what}"
    assert not can("patch", APPS, ns=B), "it can write to the other tenant"


@check("the status observer can read everything it reports on and change nothing")
def _():
    observer = "system:serviceaccount:platform-system:status-observer"
    places = [(APPS, A), ("deployments.apps", A), ("pods", A), ("endpointslices.discovery.k8s.io", A), ("configmaps/image-decisions", "platform-system")]
    if kubectl("get", "crd", "applications.argoproj.io", "--ignore-not-found", "-o", "name"):
        places.append(("applications.argoproj.io", "argocd"))

    def can(verb, what, ns):
        try:
            return kubectl("auth", "can-i", verb, what, "-n", ns, user=observer).strip() == "yes"
        except Refused:
            return False
    for what, ns in places:
        assert can("get", what, ns), f"it cannot read {what}"
        for verb in ("create", "patch", "delete"):
            assert not can(verb, what, ns), f"it can {verb} {what}"
    assert not can("get", "secrets", A)


@check("the application controller finds the tenants and works only in their namespaces")
def _():
    def can(verb, what, ns=A, *more):
        try:
            return kubectl("auth", "can-i", verb, what, "-n", ns, *more, user=CONTROLLER).strip() == "yes"
        except Refused:
            return False
    assert can("list", "namespaces") and can("watch", "namespaces"), "it cannot find the tenants"
    for what in ("deployments.apps", "services", "poddisruptionbudgets.policy", "horizontalpodautoscalers.autoscaling"):
        for verb in ("create", "patch", "delete"):
            assert can(verb, what), f"it cannot {verb} {what}"
            for ns in ("default", "kube-system", "platform-system", "argocd"):
                assert not can(verb, what, ns), f"it can {verb} {what} in {ns}"
    assert can("get", "configmaps/app-lifecycles") and can("patch", APPS, A, "--subresource=status")
    for verb, what in (("patch", APPS), ("delete", APPS), ("get", "secrets"), ("patch", "configmaps/app-lifecycles"), ("create", "pods"),
                       ("delete", "pods"), ("impersonate", "serviceaccounts"), ("create", "roles.rbac.authorization.k8s.io"),
                       ("patch", "resourcequotas"), ("patch", "networkpolicies.networking.k8s.io"), ("patch", "namespaces"), ("delete", "namespaces")):
        assert not can(verb, what), f"it can {verb} {what}"
    assert not can("get", "configmaps/image-decisions", "platform-system") and not can("patch", "configmaps/image-decisions", "platform-system")


@check("Argo CD's own account cannot write, so switching impersonation off fails closed")
def _():
    if "argocd-application-controller" not in kubectl("get", "sa", "-n", "argocd", "-o", "name", "--ignore-not-found"):
        return "skipped: Argo CD is not installed"
    view = json.loads(kubectl("config", "view", "--minify", "--flatten", "-o", "json"))
    token = kubectl("create", "token", "argocd-application-controller", "-n", "argocd").strip()
    config = {"apiVersion": "v1", "kind": "Config", "clusters": view["clusters"], "current-context": "c",
              "users": [{"name": "u", "user": {"token": token}}],
              "contexts": [{"name": "c", "context": {"cluster": view["clusters"][0]["name"], "user": "u"}}]}
    with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as handle:
        json.dump(config, handle)
    try:
        b = app("b")
        refused(lambda: apply(b, dry=True, config=handle.name), "forbidden", "argocd-application-controller")
        apply(b, user=SYNC.format(A), dry=True, config=handle.name)
        refused(lambda: apply(b, user=CONTROLLER, dry=True, config=handle.name), "impersonate")
        refused(lambda: apply(b, user="system:serviceaccount:kube-system:default", dry=True, config=handle.name), "impersonate")
    finally:
        os.unlink(handle.name)


# --- release identity and readiness ----------------------------------------
def controller_applies(ns=A, name="payments-demo"):
    """Waits for the controller, or stands in for it: render, apply the children, report the generation."""
    live = get(APPS, name, ns)
    if DEPLOYED:
        want = live["metadata"]["generation"], live["spec"]["release"]["id"]
        until(lambda: (lambda s: (s["observedGeneration"], s["release"]["id"]) == want)(get(APPS, name, ns)["status"]), "the controller")
        return
    for child in ref.render(live):
        apply(child, user=CONTROLLER, manager="platform-application-controller", force=False)
    kubectl("patch", APPS, name, "-n", ns, "--subresource=status", "--type=merge", "-p", json.dumps(
        {"status": {"observedGeneration": live["metadata"]["generation"], "release": {"id": live["spec"]["release"]["id"]}}}),
        user=CONTROLLER)


def reported(ns=A, name="payments-demo"):
    """Whether the controller calls the release that is in the spec now Ready. The stand-in never does."""
    live = get(APPS, name, ns)
    ready = next((c for c in live.get("status", {}).get("conditions", []) if c["type"] == "Ready"), {"status": "False"})
    return ready["status"] == "True" and ready["observedGeneration"] == live["metadata"]["generation"]


def pods(ns=A):
    return [p for p in get("pods", ns=ns)["items"] if not p["metadata"].get("deletionTimestamp")]


def is_ready(pod):
    return any(c["type"] == "Ready" and c["status"] == "True" for c in pod["status"].get("conditions", []))


def mark_ready(pod):
    now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    kubectl("patch", "pod", pod["metadata"]["name"], "-n", pod["metadata"]["namespace"], "--subresource=status",
            "--type=merge", "-p", json.dumps({"status": {"phase": "Running", "conditions": [
                {"type": t, "status": "True", "lastTransitionTime": now} for t in ("Ready", "ContainersReady")]}}))


def verdict(fixture, revision, ns=A, phase="Succeeded", entry="Synced", age=0):
    want = ref.load(fixture)["spec"]
    release = {"lifecycle_id": want["lifecycle"]["id"], "release_id": want["release"]["id"],
               "fingerprint": ref.fingerprint(want), "revisions": {"commit-" + fixture}}
    now = datetime.datetime.now(datetime.timezone.utc)
    argo = {"status": {"reconciledAt": (now - datetime.timedelta(seconds=age)).isoformat(), "sync": {"revision": revision},
                       "operationState": {"phase": phase},
                       "resources": [{"group": ref.GROUP, "kind": "Application", "name": "payments-demo", "status": entry},
                                     {"group": ref.GROUP, "kind": "Application", "name": "denied-app", "status": "OutOfSync"}]}}
    return ref.readiness(release, argo, get(APPS, "payments-demo", ns), get("deployment", "payments-demo", ns),
                         get("replicasets", ns=ns)["items"], get("pods", ns=ns)["items"], now)


def roll(fixture, ns=A):
    """Marks new Pods Ready one at a time. Fails if the release is called Ready early."""
    early = 0
    end = time.time() + 60
    while time.time() < end:
        claimed = reported(ns)       # read first, so whatever it claims has to be true by now
        state, why = verdict(fixture, "commit-" + fixture, ns)
        assert not claimed or state == "ready", f"the controller reported Ready early: {why}"
        if state == "ready":
            if DEPLOYED:
                until(lambda: reported(ns), "the controller to report Ready", 10)
            return early
        waiting = [p for p in pods(ns) if not is_ready(p)]
        good = [p for p in pods(ns) if is_ready(p)
                and p["metadata"]["annotations"].get(ref.RELEASE) == ref.load(fixture)["spec"]["release"]["id"]]
        early += bool(good)          # one good Pod exists, and the release is still not Ready
        if waiting:
            mark_ready(waiting[0])
        time.sleep(0.15)
    raise AssertionError(f"the rollout never finished: {why}")


@check("A, B, A: three templates, three sets of Pods, and no release is Ready early")
def _():
    controller_applies()
    until(lambda: len(pods()) == 3, "three Pods")
    assert verdict("a-first", "commit-a-first")[0] == "progressing"
    held = roll("a-first")
    assert held, "the release was never observed with only some Pods Ready"
    assert verdict("a-first", "commit-a-first", phase="Failed")[0] == "ready", "another app's failure hid this release"
    assert verdict("a-first", "commit-a-first", entry="OutOfSync")[0] == "syncing"
    assert verdict("a-first", "some-other-commit")[0] == "syncing"
    assert verdict("a-first", "commit-a-first", age=31)[0] == "unknown"

    for fixture in ("b", "a-again"):
        sync(app(fixture))
        assert verdict(fixture, "commit-" + fixture)[0] == "progressing"         # previous Pods are all Ready
        controller_applies()
        assert verdict(fixture, "commit-" + fixture)[0] == "progressing"
        roll(fixture)
    assert verdict("a-first", "commit-a-first")[0] != "ready", "the first A passed as the second A"
    assert verdict("b", "commit-b")[0] != "ready"

    sets = sorted(get("replicasets")["items"], key=lambda r: r["metadata"]["creationTimestamp"] + r["metadata"]["annotations"]["deployment.kubernetes.io/revision"])
    notes = [r["spec"]["template"]["metadata"]["annotations"] for r in sets]
    want = [ref.load(f)["spec"] for f in ("a-first", "b", "a-again")]
    assert [n[ref.RELEASE] for n in notes] == [s["release"]["id"] for s in want]
    assert [n[ref.FINGERPRINT] for n in notes] == [ref.fingerprint(s) for s in want]
    assert notes[0][ref.FINGERPRINT] == notes[2][ref.FINGERPRINT] != notes[1][ref.FINGERPRINT]
    assert all(p["metadata"]["annotations"][ref.RELEASE] == want[2]["release"]["id"] for p in pods())
    return f"held back {held} times while only some Pods were Ready, with the {'deployed controller' if DEPLOYED else 'stand-in'}"


@check("changing only the replica count is a new release and replaces every Pod")
def _():
    before = {p["metadata"]["uid"] for p in pods()}
    bigger = app("a-again", release=ident("rel", 5), scaling={"mode": "fixed", "replicas": 4})
    sync(bigger)
    controller_applies()
    end = time.time() + 60
    while time.time() < end:
        now = pods()
        if len(now) == 4 and all(is_ready(p) for p in now) and not before & {p["metadata"]["uid"] for p in now}:
            return
        for p in now:
            if not is_ready(p):
                mark_ready(p)
                break
        time.sleep(0.15)
    raise AssertionError("the old Pods were not replaced")


# --- images ----------------------------------------------------------------
@check("an image that nobody approved is refused, in a release and in a Pod")
def _():
    unknown = app("b", release=ident("rel", 20), image=ref.load("b")["spec"]["image"][:-64] + "8" * 64)
    refused(lambda: sync(unknown, dry=True), "the image digest is not approved")
    pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "probe", "namespace": A},
           "spec": {k: v for k, v in pods()[0]["spec"].items() if k in ("securityContext", "containers")}}
    pod["spec"]["containers"] = [{**{k: v for k, v in c.items() if k != "volumeMounts"}} for c in pod["spec"]["containers"]]

    def start(image):
        pod["spec"]["containers"][0]["image"] = image
        return kubectl("create", "-f", "-", "--dry-run=server", stdin=pod)
    good = ref.load("a-first")["spec"]["image"]
    start(good)
    refused(lambda: start(good[:-64] + "8" * 64), "must be approved")
    refused(lambda: start(good.split("@")[0] + ":latest"), "pinned by digest")
    refused(lambda: start("docker.io/library/demo@sha256:" + "1" * 64), "approved registry")


@check("a revoked digest: running Pods stay, new Pods are refused, and a changed release is refused")
def _():
    decide("1", "revoked")
    try:
        running = pods()
        probe = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "probe", "namespace": A},
                 "spec": {k: v for k, v in running[0]["spec"].items() if k in ("securityContext", "containers")}}
        for c in probe["spec"]["containers"]:
            c.pop("volumeMounts", None)
        until(lambda: refused(lambda: kubectl("create", "-f", "-", "--dry-run=server", stdin=probe), "not revoked"),
              "the revocation to take effect")
        kubectl("label", "pod", running[1]["metadata"]["name"], "-n", A, "contract-test=still-editable")
        kubectl("delete", "pod", running[0]["metadata"]["name"], "-n", A, "--now")
        until(lambda: any(c["type"] == "ReplicaFailure" and "revoked" in c["message"]
                          for r in get("replicasets")["items"] for c in r["status"].get("conditions", [])),
              "the replacement Pod to be refused")
        assert len([p for p in pods() if is_ready(p)]) == 3, "the other Pods did not keep running"
        live = app("a-again", release=ident("rel", 5), scaling={"mode": "fixed", "replicas": 4})
        sync(live)                                                               # unchanged: still accepted
        changed = app("b", release=ident("rel", 6))
        refused(lambda: sync(changed, dry=True), "image digest is revoked")
        changed["spec"]["image"] = changed["spec"]["image"].replace("1" * 64, "2" * 64)
        sync(changed, dry=True)
        ended = copy.deepcopy(live)
        ended["spec"]["release"]["id"], ended["spec"]["lifecycle"]["state"] = ident("rel", 7), "Decommissioned"
        register(ident("lc", 1), "payments-demo:retired")
        until(lambda: sync(ended, dry=True), "decommission to be accepted with a revoked image")
        register(ident("lc", 1), "payments-demo:active")
    finally:
        decide("1", "approved")          # only here: a real revocation is final


# --- replica ownership -----------------------------------------------------
@check("replica ownership moves to the autoscaler and back without a scale-down")
def _():
    main, handoff = "platform-application-controller", "platform-replicas-handoff"
    base = ref.render({**app("a-first", ns=B, name="scaled", life=ident("lc", 9)),
                       "metadata": {"name": "scaled", "namespace": B, "uid": "x"}})[0]
    del base["metadata"]["ownerReferences"]
    auto = copy.deepcopy(base)
    del auto["spec"]["replicas"]

    def count():
        return get("deployment", "scaled", B)["spec"]["replicas"]
    apply(base, user=CONTROLLER, manager=main, force=False)
    apply(auto, user=CONTROLLER, manager=main, force=False)
    assert count() == 1, "dropping the field no longer resets it; simplify the handoff"
    apply(base, user=CONTROLLER, manager=main, force=False)
    # Fixed to auto: a second manager holds the current count while the first lets go.
    apply({"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "scaled", "namespace": B},
           "spec": {"replicas": count()}}, user=CONTROLLER, manager=handoff, force=False)
    apply(auto, user=CONTROLLER, manager=main, force=False)
    assert count() == 3
    kubectl("scale", "deployment", "scaled", "-n", B, "--replicas=5")            # as the autoscaler does
    apply(auto, user=CONTROLLER, manager=main, force=False)
    assert count() == 5, "the controller fought the autoscaler"
    # Auto to fixed: after the autoscaler is gone, take the field back once, by force.
    refused(lambda: apply(base, user=CONTROLLER, manager=main, force=False), "conflict")
    apply(base, user=CONTROLLER, manager=main, force=True)
    assert count() == 3
    kubectl("delete", "deployment", "scaled", "-n", B, "--wait=false")


# --- retirement ------------------------------------------------------------
def delete_app(uid, name="payments-demo"):
    path = f"/apis/{ref.GROUP}/v1alpha1/namespaces/{A}/applications/{name}"
    kubectl("delete", "--raw", path, "-f", "-", user=MERGE,
            stdin={"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": {"uid": uid}})


@check("a retired app cannot come back: before archive, after it, and after its name is reused")
def _():
    life = ident("lc", 1)
    stale = app("b", release=ident("rel", 8))
    ended = app("a-again", release=ident("rel", 9))
    ended["spec"]["lifecycle"]["state"] = "Decommissioned"
    refused(lambda: sync(ended, dry=True), "does not admit")                      # retirement not registered yet
    register(life, "payments-demo:retired")
    denied(stale, "retired")
    uid = get(APPS, "payments-demo")["metadata"]["uid"]
    foreign = json.loads(kubectl("create", "-f", "-", "-o", "json", stdin={           # it has the app's name and belongs to nobody
        "apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler", "metadata": {"name": "payments-demo", "namespace": A},
        "spec": {"maxReplicas": 3, "scaleTargetRef": {"apiVersion": "apps/v1", "kind": "Deployment", "name": "somebody-elses"}}}))
    slow = pods()[0]["metadata"]["name"]                                         # this Pod takes its time to stop

    def hold(value):
        kubectl("patch", "pod", slow, "-n", A, "--type=merge", "-p", json.dumps({"metadata": {"finalizers": value}}))

    def left():
        kinds = "deployment,replicaset,pod,service,endpointslice,poddisruptionbudget"
        found = json.loads(kubectl("get", kinds, "-n", A, "-l", f"{ref.GROUP}/lifecycle={life}", "-o", "json"))["items"]
        return [f"{o['kind']} {o['metadata']['name']}" for o in found]

    def deleting():
        return next(c for c in get(APPS, "payments-demo")["status"]["conditions"] if c["type"] == "Deleting")
    hold(["sanad.internal/contract-test"])
    sync(ended)
    if not DEPLOYED:
        for kind in ("deployment", "service", "poddisruptionbudget"):
            kubectl("delete", kind, "payments-demo", "-n", A, "--wait=false", user=CONTROLLER)
    until(lambda: not [x for x in left() if x.split()[0] in ("Service", "EndpointSlice", "PodDisruptionBudget")] and not pods(), "everything but the slow Pod to go", 60)
    if DEPLOYED:
        assert deleting()["status"] == "True" and slow in deleting()["message"], deleting()
    hold(None)
    if DEPLOYED:
        until(lambda: deleting()["reason"] == "Removed", "the controller to report the end", 60)
        assert left() == [], f"the controller reported the end too early: {left()}"
    until(lambda: left() == [], "the workload to disappear", 60)
    kept = get("horizontalpodautoscaler", "payments-demo")
    assert kept["metadata"]["uid"] == foreign["metadata"]["uid"], "a foreign object was deleted"
    refused(lambda: sync(app("b", release=ident("rel", 10)), dry=True), "cannot return")   # the CRD refuses it too

    register(life, "payments-demo:archived")
    fresh = {**ended, "metadata": {**ended["metadata"], "name": "payments-demo"}}
    changed = copy.deepcopy(fresh)
    changed["spec"]["release"]["id"] = ident("rel", 11)
    denied(changed, "archived")                                                  # the drain probe
    sync(ended)                                                                  # an unchanged re-apply is harmless
    refused(lambda: delete_app("00000000-0000-0000-0000-000000000000"), "UID in the precondition")
    delete_app(uid)
    until(lambda: not kubectl("get", APPS, "payments-demo", "-n", A, "--ignore-not-found", "-o", "name"), "deletion")
    for old in (stale, ended, app("a-first")):
        refused(lambda: sync(old, dry=True), "archived")

    reborn = app("a-first", life=ident("lc", 12), release=ident("rel", 12))
    register(ident("lc", 12), "payments-demo:active")
    admitted(reborn)
    sync(reborn)
    assert get(APPS, "payments-demo")["metadata"]["uid"] != uid
    for old in (stale, ended, app("a-first")):
        refused(lambda: sync(old, dry=True))


def keep_pods_off_nodes():
    """No scheduler has the name contract-test, so nothing ever starts in the two namespaces."""
    name = f"contract-{RUN}"
    kubectl("apply", "-f", "-", stdin=yaml.safe_dump_all([
        {"apiVersion": "admissionregistration.k8s.io/v1", "kind": "MutatingAdmissionPolicy", "metadata": {"name": name}, "spec": {
            "failurePolicy": "Fail", "reinvocationPolicy": "Never",
            "matchConstraints": {
                "namespaceSelector": {"matchExpressions": [{"key": "kubernetes.io/metadata.name", "operator": "In", "values": [A, B]}]},
                "resourceRules": [{"apiGroups": [""], "apiVersions": ["v1"], "operations": ["CREATE"], "resources": ["pods"]}]},
            "mutations": [{"patchType": "ApplyConfiguration",
                           "applyConfiguration": {"expression": 'Object{spec: Object.spec{schedulerName: "contract-test"}}'}}]}},
        {"apiVersion": "admissionregistration.k8s.io/v1", "kind": "MutatingAdmissionPolicyBinding", "metadata": {"name": name},
         "spec": {"policyName": name}}]))
    spec = ref.render({**app(), "metadata": {"name": "trial", "namespace": A, "uid": "x"}})[0]["spec"]["template"]["spec"]
    trial = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "trial", "namespace": A}, "spec": spec}
    until(lambda: json.loads(kubectl("create", "-f", "-", "-o", "json", "--dry-run=server", stdin=trial))["spec"]["schedulerName"] == "contract-test",
          "the policy that keeps Pods off the nodes")


def deployed():
    return kubectl("get", "deployment", "application-controller", "-n", "platform-system", "--ignore-not-found", "-o", "jsonpath={.status.readyReplicas}") != ""


def install(tenant):
    docs = [d for d in yaml.safe_load_all((ROOT / "tenant.yaml").read_text().replace("TENANT", tenant)) if d]
    # The Argo CD objects are only checked, so a running Argo CD never starts syncing them.
    cluster = [d for d in docs if not d["apiVersion"].startswith("argoproj.io")]
    kubectl("apply", "-f", "-", stdin=yaml.safe_dump_all(cluster))
    if kubectl("get", "crd", "appprojects.argoproj.io", "--ignore-not-found", "-o", "name"):
        kubectl("apply", "--dry-run=server", "-f", "-", stdin=yaml.safe_dump_all([d for d in docs if d not in cluster]))


def context():
    return CONTEXT or kubectl("config", "current-context").strip()


def only_on_kind():
    if not context().startswith("kind-"):
        sys.exit(f"Refusing to run: context {context()!r} is not a disposable kind cluster.")


if __name__ == "__main__":
    only_on_kind()
    version = json.loads(kubectl("version", "-o", "json"))["serverVersion"]
    try:
        for namespace in (A, B):
            install(namespace)
        for digit in "123459":
            decide(digit, "approved")
        # Nobody has approved this one. The tests of the merge service approve all sixteen digits
        # of the fixtures, and leave that behind for each other.
        decide("8", None)
        until(lambda: get("resourcequota", "tenant-quota", A).get("status", {}).get("hard"), "the quota")
        keep_pods_off_nodes()
        DEPLOYED = deployed()
        print("The deployed application controller takes part." if DEPLOYED else "A stand-in plays the application controller, because none is deployed.")
        for name, fn in CHECKS:
            try:
                detail = fn()
                results.append(True)
                print(f"{'skip' if detail and detail.startswith('skipped') else 'pass'}  {name}" + (f"  ({detail})" if detail else ""))
            except Exception as exc:
                results.append(False)
                print(f"FAIL  {name}: {type(exc).__name__}: {str(exc)[:400]}")
    finally:
        for digit in "123459":
            decide(digit, None)
        kubectl("delete", "mutatingadmissionpolicybinding,mutatingadmissionpolicy", f"contract-{RUN}", "--ignore-not-found")
        kubectl("delete", "namespace", A, B, "--wait=false", "--ignore-not-found")
    print(f"{sum(results)} of {len(results)} checks passed on Kubernetes {version['major']}.{version['minor']}")
    sys.exit(0 if all(results) else 1)
