#!/usr/bin/env python3
"""Package 3.2: the number of replicas moves between the controller and the autoscaler.

    tests/m3/m3_02_autoscaling.py         # about fifteen minutes

Needs the lab with metrics-server, its services and `make controller`. The checks run the
platform's processes on this computer. A client in the tenant asks the app five times a
second. Two more keep the CPU of its Pods busy, so that the autoscaler has work.
"""
import json
import time

from common import Requests, lab, m1, revoke
from images import Image
from lib import check, evidence, kubectl, main, until


def auto(image, least, most, percent=50, **config):
    """The spec of an app that the autoscaler looks after. Its CPU is small, so a little load is enough."""
    spec = lab.wanted(image, **config)
    spec["scaling"] = {"mode": "auto", "minReplicas": least, "maxReplicas": most, "targetCPUUtilization": percent}
    spec["resources"] = {"requests": {"cpu": "50m", "memory": "16Mi"}, "limits": {"cpu": "200m", "memory": "32Mi"}}
    return spec


def fixed(image, replicas, **config):
    return {**auto(image, 1, 1, **config), "scaling": {"mode": "fixed", "replicas": replicas}}


def change(app, spec):
    """Requests a change, approves it, and waits until it is merged."""
    operation = alpha.accepted(alpha.path(app, "changes"), {"baseRelease": alpha.app(app)["desiredRelease"], "spec": spec})
    alpha.approve(operation)
    alpha.merged(operation)
    return operation


def scaler(app="web"):
    found = alpha.kubectl("get", "hpa", app, "--ignore-not-found", "-o", "json")
    return json.loads(found) if found else None


def deployment(app="web"):
    return json.loads(alpha.kubectl("get", "deployment", app, "-o", "json"))


class Load:
    """Two clients that keep the app's CPU busy, for 20 ms in each request. That is a part of
    what a Pod may use, so other requests still get their answers in time."""

    def __init__(self, app):
        script = f"for i in 1 2; do (while :; do wget -q -T 5 -O - 'http://{app}/work?ms=20' >/dev/null; sleep 0.1; done) & done; wait"
        self.app, self.follow = app, m1.Follow(lambda _: None, "exec", "-n", alpha.name, "client", "--", "sh", "-c", script)

    def stop(self):
        self.follow.process.kill()                      # the shell in the Pod goes on without it
        alpha.kubectl("exec", "client", "--", "pkill", "-f", f"{self.app}/work", ok=False)


def active(app="web", status="True"):
    """Whether the autoscaler has its metrics, by its own condition."""
    return any(c["type"] == "ScalingActive" and c["status"] == status for c in scaler(app)["status"].get("conditions", []))


def owners():
    """Who owns the number of replicas, by the API server's record of every field."""
    fields = deployment()["metadata"].get("managedFields") or json.loads(
        alpha.kubectl("get", "deployment", "web", "-o", "json", "--show-managed-fields"))["metadata"]["managedFields"]
    return {f["manager"] for f in fields if "f:replicas" in f.get("fieldsV1", {}).get("f:spec", {})}


def switched(operation, before, started, why):
    """Waits for the end of a switch, and looks at everything that happened to the number meanwhile."""
    alpha.reach(operation, "Ready", timeout=300)
    wanted, serving = numbers.since(started), available.since(started)
    answers = asked.since(started)
    evidence("switches.txt").open("a").write(f"{why}: {before} before, then wanted {wanted}, available {serving}, answers {answers}\n")
    assert None not in answers, f"{why}: {answers}"
    return [int(n) for n in wanted if n], [int(n or 0) for n in serving], answers


@check("setup: an app with three fixed replicas answers without a gap")
def _():
    global platform, alpha, asked, numbers, available, image
    platform = lab.Platform("m3_02")
    alpha = platform.tenant("as-alpha")
    platform.start()
    image = Image("scaled", like="a")
    operation = alpha.accepted(alpha.path(), {"name": "web", "spec": fixed(image, 3)})
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    asked = Requests(alpha, "web")
    numbers = m1.Changes("deployment", "web", "-n", alpha.name, path="{.spec.replicas}")
    available = m1.Changes("deployment", "web", "-n", alpha.name, path="{.status.availableReplicas}")
    until(lambda: numbers.seen and available.seen, "the first values", 30)
    assert numbers.seen[-1][1] == available.seen[-1][1] == "3", (numbers.seen, available.seen)


@check("from fixed to automatic under load: the number never drops, the autoscaler takes over and adds Pods")
def _():
    global load
    load, started = Load("web"), time.monotonic()
    operation = change("web", auto(image, 2, 6))
    wanted, serving, answers = switched(operation, 3, started, "fixed to automatic")
    assert all(n >= 3 for n in wanted + serving), (wanted, serving)
    grown = until(lambda: (n := deployment()["spec"]["replicas"]) > 3 and n, "the autoscaler to add Pods", 180, 1)
    until(lambda: deployment()["status"].get("availableReplicas", 0) >= grown, "the new Pods", 120, 1)
    assert min(int(n) for n in numbers.since(started)) >= 3, numbers.since(started)
    assert "platform-application-controller" not in owners(), owners()
    status = alpha.app("web")
    assert status["health"]["status"] in ("Ready", "Progressing") and status["health"]["replicas"]["desired"] >= grown, status
    return f"3, then {', '.join(numbers.since(started))} Pods. {answers['a']} requests and none without an answer"


@check("from automatic to fixed under load: the number goes straight to the approved one")
def _():
    started, before = time.monotonic(), deployment()["spec"]["replicas"]
    operation = change("web", fixed(image, before))
    wanted, serving, answers = switched(operation, before, started, "automatic to fixed")
    # The autoscaler may have added a Pod in the moment before it was deleted.
    assert all(n >= before for n in wanted + serving), (before, wanted, serving)
    assert scaler() is None and deployment()["spec"]["replicas"] == before
    # The API server keeps the deleted autoscaler in its record as long as the number is the same. Nothing acts for it any more.
    assert owners() - {"kube-controller-manager"} == {"platform-application-controller"}, owners()
    time.sleep(30)                                      # nothing changes the number any more, whatever the load is
    assert deployment()["spec"]["replicas"] == before
    return f"{before} Pods. {answers['a']} requests and none without an answer"


@check("the controller's leader is killed in the middle of a switch, three times in each direction: still no drop")
def _():
    least, kills = deployment()["spec"]["replicas"], 6
    for n in range(kills):
        started = time.monotonic()
        operation = change("web", auto(image, least, 6, 80) if n % 2 == 0 else fixed(image, least))
        release = ["get", "applications.sanad.internal", "web", "-o", "jsonpath={.spec.release.id}"]
        until(lambda: alpha.kubectl(*release) == f"rel-{operation}", "the release in the cluster", 120, 0.02)
        time.sleep(0.05 * (n // 2))
        kubectl("delete", "pod", m1.leader(), "-n", "platform-system", "--grace-period=0", "--force")
        wanted, serving, _ = switched(operation, least, started, f"leader killed, switch {n + 1}")
        assert all(count >= least for count in wanted + serving), (n, least, wanted, serving)
        assert (scaler() is None) == (n % 2 == 1), n
    until(lambda: m1.two_replicas(), "both replicas of the controller", 60)
    return f"{kills} leaders, {least} Pods all the time"


@check("without metrics, the number of Pods stays as it is even under load, and it grows by itself when they are back")
def _():
    operation = alpha.accepted(alpha.path(), {"name": "blind", "spec": auto(image, 2, 4)})
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    until(lambda: active("blind"), "the autoscaler to have its metrics", 120)
    kubectl("scale", "deployment", "metrics-server", "-n", "kube-system", "--replicas=0")
    try:
        until(lambda: active("blind", "False"), "the autoscaler to miss its metrics", 180)
        why = next(c for c in scaler("blind")["status"]["conditions"] if c["type"] == "ScalingActive")
        more = Load("blind")
        for _ in range(75):                             # with metrics, this load has added Pods within that time
            assert deployment("blind")["spec"]["replicas"] == 2 and alpha.app("blind")["health"]["status"] == "Ready"
            time.sleep(1)
    finally:
        kubectl("scale", "deployment", "metrics-server", "-n", "kube-system", "--replicas=1")
    kubectl("rollout", "status", "deployment/metrics-server", "-n", "kube-system", "--timeout=180s")
    until(lambda: deployment("blind")["spec"]["replicas"] > 2, "more Pods", 240)
    more.stop()
    assert deployment("blind")["spec"]["replicas"] <= 4
    return f"2 Pods for 75 s. The autoscaler says: {why['reason']}"


@check("the autoscaler cannot add a Pod with a revoked image, and the app says why")
def _():
    other = Image("doomed", like="a")
    operation = alpha.accepted(alpha.path(), {"name": "doomed", "spec": auto(other, 2, 5)})
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    revoke(platform, other, "A test of package 3.2")
    alpha.health("doomed", "Ready", "image_revoked")
    more = Load("doomed")
    until(lambda: deployment("doomed")["spec"]["replicas"] > 2, "the autoscaler to ask for more", 240)
    time.sleep(20)
    pods = [p for p in alpha.pods("doomed") if p["status"]["phase"] == "Running"]
    found = alpha.app("doomed")["health"]
    more.stop()
    assert len(pods) == 2 and found["reason"] == "image_revoked" and found["replicas"]["available"] == 2, (len(pods), found)
    return f"{found['status']}, {found['reason']}, {found['replicas']}"


@check("every request of the whole run was answered")
def _():
    asked.stop()
    answers = asked.since()
    assert set(answers) == {"a"}, answers
    return f"{answers['a']} requests"


if __name__ == "__main__":
    main()
