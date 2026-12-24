#!/usr/bin/env python3
"""Runs checks M0-07 and M0-08 against a running Argo CD.

    python3 contracts/tests/test_argocd.py \\
        --read-url http://forge-http.forge.svc:3000/{tenant}/apps.git \\
        --push-url http://USER:TOKEN@127.0.0.1:3000/{tenant}/apps.git

Needs a context named "kind-...", Argo CD, and the four files application-crd.yaml,
platform.yaml, admission.yaml and argocd.yaml. {tenant} becomes argo-a and argo-b.
Create both repositories first, without branch protection: the script overwrites their
main branch. Argo CD reads --read-url and this script pushes to --push-url. If the forge
shows nothing without an account, give Argo CD the credentials for both repositories first.
In the lab, tests/m0/m0_07_argocd.py does all of this.

Takes about 20 minutes, ten of them for one deliberate refusal. Use --refusal-minutes 1
while trying things out. The last check reads the API server's audit log inside the
cluster's control-plane container. For another kind of cluster, name a file instead with
--audit-log.
"""
import argparse
import datetime
import json
import pathlib
import subprocess
import sys
import tempfile
import time

import yaml

import reference as ref
import test_kubernetes as k8s
from test_merge_rules import Repository

A, B = "argo-a", "argo-b"
CHECKS, results = [], []
kubectl, until = k8s.kubectl, k8s.until


def check(name):
    def wrap(fn):
        CHECKS.append((name, fn))
        return fn
    return wrap


class Repo:
    """The tenant's repository. publish() stands in for the merge service."""

    def __init__(self, tenant, folder, push_url):
        self.url, self.count = push_url.format(tenant=tenant), 0
        self.git = Repository(folder / f"{tenant}.git")
        for path in [self.git.path] + ([pathlib.Path(self.url[7:])] if self.url.startswith("file://") else []):
            if not path.exists():
                subprocess.run(["git", "init", "-q", "--bare", "-b", "main", str(path)], check=True)
        readme = self.git.git("hash-object", "-w", "--stdin", stdin="One file per app.\n")
        empty = self.git.git("mktree", stdin="")
        self.push(self.git.commit(self.git.tree_with(empty, "apps/README.md", readme), [], "Start\n", "operator", int(time.time())), "--force")

    def push(self, commit, *options):
        self.git.git("update-ref", "refs/heads/main", commit)
        self.git.git("push", "-q", *options, self.url, "main:main")

    def publish(self, app, obj):
        self.count += 1
        blob = obj and self.git.git("hash-object", "-w", "--stdin", stdin=yaml.safe_dump(obj))
        tree = self.git.tree_with("main", f"apps/{app}.yaml", blob)
        self.push(self.git.commit(tree, [self.head()], f"{app} {self.count}\n", "merge-service", int(time.time())))
        return self.head()

    def head(self):
        return self.git.git("rev-parse", "main")


def release(ns, app, n, life, image="1", state="Active"):
    obj = ref.load("a-first")
    obj["metadata"].update(namespace=ns, name=app)
    obj["spec"]["image"] = obj["spec"]["image"][:-64] + (image * 64)[:64]
    obj["spec"]["lifecycle"].update(id=k8s.ident("lc", life), state=state)
    obj["spec"]["release"]["id"] = k8s.ident("rel", n)
    return obj


def argo(name):
    return k8s.get("applications.argoproj.io", name, "argocd")


def live(ns, app):
    """The release ID in the cluster, or None."""
    text = kubectl("get", k8s.APPS, app, "-n", ns, "--ignore-not-found", "-o", "json")
    return json.loads(text)["spec"]["release"]["id"] if text.strip() else None


def message(name):
    """What Argo CD says about its last sync. Some refusals stand only beside the app they concern."""
    status = argo(name).get("status", {})
    sync = status.get("operationState", {})
    notes = (sync.get("syncResult") or {}).get("resources") or []
    return " | ".join([sync.get("message", "")] + [n.get("message", "") for n in notes + status.get("conditions", [])])


def patch(kind, name, body):
    kubectl("patch", kind, name, "-n", "argocd", "--type=merge", "-p", json.dumps(body))


def wait_live(ns, app, n, what, timeout=120):
    start = time.time()
    until(lambda: live(ns, app) == k8s.ident("rel", n), what, timeout)
    return time.time() - start


def entry(name, app):
    rows = argo(name)["status"].get("resources", [])
    return next((r for r in rows if r["kind"] == "Application" and r["name"] == app), {})


# --- M0-07: who syncs ---------------------------------------------------------
@check("a tenant repository with no apps is Synced")
def _(repos):
    until(lambda: argo(f"tenant-{A}")["status"]["sync"]["status"] == "Synced", "the empty repository to be Synced", 120)
    assert not argo(f"tenant-{A}")["status"].get("conditions"), message(f"tenant-{A}")


@check("approved releases sync by themselves, as the tenant's own account")
def _(repos):
    k8s.register(k8s.ident("lc", 1), "web:active", A)
    times = []
    for n in (1, 2, 3):
        head = repos[A].publish("web", release(A, "web", n, 1, image=str(n)))
        times.append(wait_live(A, "web", n, f"release {n}"))
        until(lambda: (entry(f"tenant-{A}", "web").get("status"), argo(f"tenant-{A}")["status"]["sync"]["revision"]) == ("Synced", head),
              "Argo CD to report the release", 60)
    return "push to live spec: " + ", ".join(f"{t:.0f} s" for t in times)


@check("the default project deploys nothing")
def _(repos):
    stray = {**argo(f"tenant-{A}"), "metadata": {"name": "argo-stray", "namespace": "argocd"}}
    stray["spec"]["project"] = "default"
    stray.pop("status", None), stray.pop("operation", None)
    kubectl("create", "-f", "-", stdin=stray)
    try:
        return until(lambda: "not permitted in project 'default'" in message("argo-stray") and "not permitted in project 'default'",
                     "the default project to be refused", 60)
    finally:
        kubectl("delete", "applications.argoproj.io", "argo-stray", "-n", "argocd")


MAPPING = [{"server": "https://kubernetes.default.svc", "namespace": A, "defaultServiceAccount": "tenant-sync"}]
SWITCH = "application.sync.impersonation."
UNSAFE = {
    "no mapping": ([], {}, "no matching service account"),
    "another tenant's account": ([{**MAPPING[0], "defaultServiceAccount": f"{B}:tenant-sync"}], {}, f"system:serviceaccount:{B}:tenant-sync"),
    "impersonation off": (MAPPING, {SWITCH + "enabled": "false"}, "argocd-application-controller"),
    "enforcement off and no mapping": ([], {SWITCH + "enforced": "false"}, "argocd-application-controller"),
}


@check("every wrong identity setting refuses the sync, and the release syncs once it is corrected")
def _(repos):
    seen = []
    for n, (what, (mapping, settings, words)) in enumerate(UNSAFE.items(), 10):
        before = live(A, "web")
        patch("appproject", f"tenant-{A}", {"spec": {"destinationServiceAccounts": mapping}})
        patch("configmap", "argocd-cm", {"data": settings})
        try:
            time.sleep(3)
            repos[A].publish("web", release(A, "web", n, 1, image="4"))
            until(lambda: words in message(f"tenant-{A}"), f"a refusal with {what}", 150)
            assert live(A, "web") == before, f"{what}: the release was applied"
        finally:
            patch("appproject", f"tenant-{A}", {"spec": {"destinationServiceAccounts": MAPPING}})
            patch("configmap", "argocd-cm", {"data": {SWITCH + "enabled": "true", SWITCH + "enforced": "true"}})
        seen.append(f"{what}: {wait_live(A, 'web', n, 'recovery after ' + what, 150):.0f} s to recover")
    return "; ".join(seen)


# --- M0-08: refusals ------------------------------------------------------------
@check("one refused app does not hold back another app in the same tenant")
def _(repos):
    name = f"tenant-{A}"
    k8s.register(k8s.ident("lc", 3), "other:active", A)
    repos[A].publish("other", release(A, "other", 30, 3))
    wait_live(A, "other", 30, "the second app")
    repos[A].publish("refused", release(A, "refused", 20, 2))                      # its lifecycle is not registered
    until(lambda: "unregistered" in message(name), "the refusal", 120)
    head = repos[A].publish("other", release(A, "other", 31, 3, image="5"))
    taken = wait_live(A, "other", 31, "the healthy app", 150)
    until(lambda: entry(name, "other").get("status") == "Synced" and argo(name)["status"]["sync"]["revision"] == head,
          "the healthy app's own entry", 60)
    state = argo(name)["status"]
    assert entry(name, "refused")["status"] == "OutOfSync" and state["sync"]["status"] == "OutOfSync"
    assert state["operationState"]["phase"] != "Succeeded", "the overall phase no longer hides behind the refused app"
    return f"{taken:.0f} s, while the overall phase was {state['operationState']['phase']}"


@check("a refused change of a running app does not hold back another app either")
def _(repos):
    # While it compares, Argo CD could ask the API server. A refusal there would stop the whole tenant.
    name = f"tenant-{A}"
    repos[A].publish("other", release(A, "other", 34, 3, image="70"))              # nobody approves this one, unlike 000... to fff...
    until(lambda: "not approved" in message(name), "the refusal", 120)
    head = repos[A].publish("web", release(A, "web", 35, 1, image="5"))
    taken = wait_live(A, "web", 35, "the healthy app", 150)
    until(lambda: entry(name, "web").get("status") == "Synced" and argo(name)["status"]["sync"]["revision"] == head, "the healthy app's own entry", 60)
    assert live(A, "other") == k8s.ident("rel", 31) and entry(name, "other")["status"] == "OutOfSync", "the refused change was applied"
    repos[A].publish("other", release(A, "other", 31, 3, image="5"))
    until(lambda: entry(name, "other").get("status") == "Synced", "the other app to be Synced again", 120)
    return f"{taken:.0f} s"


@check("Argo CD's status never gets older than the 30-second freshness bound")
def _(repos):
    oldest, end = 0, time.time() + 60
    while time.time() < end:                                                        # the refused app is still there
        seen = datetime.datetime.fromisoformat(argo(f"tenant-{A}")["status"]["reconciledAt"].replace("Z", "+00:00"))
        oldest = max(oldest, (datetime.datetime.now(datetime.timezone.utc) - seen).total_seconds())
        time.sleep(0.5)
    assert oldest < 30, f"it was {oldest:.0f} s old; lower timeout.reconciliation"
    return f"at most {oldest:.0f} s in one minute"


@check("an app can be archived while another app in the tenant is refused")
def _(repos):
    name, life = f"tenant-{A}", k8s.ident("lc", 3)
    k8s.register(life, "other:retired", A)
    repos[A].publish("other", release(A, "other", 32, 3, image="5", state="Decommissioned"))
    wait_live(A, "other", 32, "retirement", 150)
    old = release(A, "other", 33, 3, image="5", state="Decommissioned")
    head = repos[A].publish("other", None)
    until(lambda: argo(name)["status"]["sync"]["revision"] == head, "Argo CD to observe the removal", 120)
    running = argo(name)["status"]["operationState"]
    k8s.register(life, "other:archived", A)
    k8s.denied(old, "archived")                                                     # the drain probe
    uid = k8s.get(k8s.APPS, "other", A)["metadata"]["uid"]
    kubectl("delete", "--raw", f"/apis/{ref.GROUP}/v1alpha1/namespaces/{A}/applications/other", "-f", "-", user=k8s.MERGE,
            stdin={"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": {"uid": uid}})
    time.sleep(45)
    assert live(A, "other") is None, "Argo CD created it again"
    assert running["phase"] == "Running", "expected the refused app to keep the operation open"
    return f"Argo CD's operation had been open since {running['startedAt']}"


@check("a release refused for a long time syncs unaided once admission recovers")
def _(repos):
    minutes = OPTIONS.refusal_minutes
    k8s.register(k8s.ident("lc", 4), "wrong-name:active", A)
    repos[A].publish("patient", release(A, "patient", 40, 4))
    until(lambda: "does not admit" in message(f"tenant-{A}"), "the refusal", 120)
    until(lambda: argo(f"tenant-{A}")["status"]["sync"]["revision"] == repos[A].head(), "the last push to be observed", 60)
    time.sleep(minutes * 60)
    assert live(A, "patient") is None
    kubectl("patch", "configmap", "app-lifecycles", "-n", A, "--type=merge", "-p",
            json.dumps({"data": {k8s.ident("lc", 4): "patient:active"}}))
    taken = wait_live(A, "patient", 40, "the refused release", 90)
    retries = argo(f"tenant-{A}")["status"]["operationState"].get("retryCount", 0)
    return f"refused for {minutes:g} min, then synced in {taken:.0f} s at retry {retries}"


@check("a corrected commit replaces a refused one without a restart")
def _(repos):
    repos[A].publish("refused", None)
    until(lambda: argo(f"tenant-{A}")["status"].get("operationState", {}).get("phase") == "Succeeded"
          or argo(f"tenant-{A}")["status"]["sync"]["status"] == "Synced", "the tenant to be Synced again", 150)


@check("Argo CD undoes an emergency edit of the live spec")
def _(repos):
    edited = k8s.get(k8s.APPS, "web", A)
    want = edited["spec"]["release"]["id"]
    changed = {"spec": {"release": {"id": k8s.ident("rel", 99)}, "image": edited["spec"]["image"][:-64] + "9" * 64}}
    kubectl("patch", k8s.APPS, "web", "-n", A, "--type=merge", "-p", json.dumps(changed),
            "--as=on-call", "--as-group=platform:break-glass", "--as-group=system:masters")
    start = time.time()
    until(lambda: live(A, "web") == want, "the edit to be undone", 120)
    return f"{time.time() - start:.0f} s"


def audit_events():
    """Every event in the audit log. Only root can read the log, so it is read inside the node."""
    node = k8s.context().removeprefix("kind-") + "-control-plane"
    command = ["cat", OPTIONS.audit_log] if OPTIONS.audit_log else \
        ["docker", "exec", node, "sh", "-c", "cat /var/log/kubernetes/audit/*.log"]
    with subprocess.Popen(command, stdout=subprocess.PIPE, text=True, encoding="utf-8") as process:
        for line in process.stdout:
            if line.endswith("\n"):                                                 # the last one may still be growing
                yield json.loads(line)
    assert process.returncode == 0, f"cannot read the audit log: {' '.join(command)}"


@check("the audit log: every accepted change of a spec was made as the tenant's sync account")
def _(repos):
    writers = {}
    for event in audit_events():
        target = event.get("objectRef", {})
        if (target.get("apiGroup"), target.get("resource"), target.get("namespace")) != (ref.GROUP, "applications", A):
            continue
        if target.get("subresource") or event["verb"] not in ("create", "update", "patch") or "dryRun" in event["requestURI"]:
            continue
        who = event["user"]["username"].split(":")[-1], event.get("impersonatedUser", {}).get("username", "itself")
        ok = event["responseStatus"]["code"] < 300
        writers.setdefault((who, ok), 0)
        writers[who, ok] += 1
    accepted = {who for (who, ok) in writers if ok}
    sync = "argocd-application-controller", f"system:serviceaccount:{A}:tenant-sync"
    assert sync in accepted, "the log shows no sync of this tenant, so it is the wrong log or it is incomplete"
    assert accepted <= {sync, ("admin", "on-call"), ("kubernetes-admin", "on-call")}, accepted
    return "; ".join(f"{a} as {b.split(':', 2)[-1]}: {n} {'accepted' if ok else 'refused'}" for ((a, b), ok), n in sorted(writers.items()))


def install(tenant, read_url):
    text = (k8s.ROOT / "tenant.yaml").read_text().replace("http://sanad-forge:3000/REPOSITORY.git", read_url.format(tenant=tenant))
    kubectl("apply", "-f", "-", stdin=text.replace("TENANT", tenant))


def remove():
    for tenant in (A, B):
        kubectl("delete", "applications.argoproj.io,appprojects.argoproj.io", f"tenant-{tenant}", "-n", "argocd", "--ignore-not-found")
    kubectl("delete", "namespace", A, B, "--ignore-not-found", "--timeout=120s")
    for digit in "123459":
        k8s.decide(digit, None)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--read-url", required=True)
    parser.add_argument("--push-url", required=True)
    parser.add_argument("--audit-log")
    parser.add_argument("--refusal-minutes", type=float, default=10)
    OPTIONS = parser.parse_args()
    k8s.only_on_kind()
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as folder:
        remove()
        try:
            repos = {t: Repo(t, pathlib.Path(folder), OPTIONS.push_url) for t in (A, B)}
            for t in (A, B):
                install(t, OPTIONS.read_url)
            for digit in "123459":
                k8s.decide(digit, "approved")
            for name, fn in CHECKS:
                try:
                    detail = fn(repos)
                    results.append(True)
                    print(f"pass  {name}" + (f"  ({detail})" if detail else ""), flush=True)
                except Exception as exc:
                    results.append(False)
                    print(f"FAIL  {name}: {type(exc).__name__}: {str(exc)[:500]}", flush=True)
        finally:
            remove()
    print(f"{sum(results)} of {len(results)} checks passed")
    sys.exit(0 if all(results) else 1)
