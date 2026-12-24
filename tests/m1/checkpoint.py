#!/usr/bin/env python3
"""The checkpoint of M1: the controller on its own (about nine minutes).

    lab/venv/bin/python tests/m1/checkpoint.py

Needs the lab, its registry, and `make controller`. It shows three things with real Pods: a
rollout of the signed test service, a repeated reconcile that changes nothing, and a new
version that never becomes ready. That one must never be reported as Ready, and the old
version has to answer every request until the owner of the app has sent a better one.
"""
import json
import time

import yaml

from lab import CONTROLLER, App, Follow, Requests, decide, images, keep_log, leader, sign, tenant, two_replicas, until
from lib import check, evidence, kubectl, main, objects

SPACE = "m1-checkpoint"
LAB, STATUS = {}, []


def table():
    """What `kubectl get` shows of the app, below the line of the check."""
    print("".join(f"      {line}\n" for line in kubectl("get", "applications.sanad.internal", "-n", SPACE).splitlines()), end="", flush=True)


def note(line):
    """Keeps every state in which the app was reported."""
    if line and (not STATUS or STATUS[-1][1:] != tuple(line.split("|"))):
        STATUS.append((time.monotonic(), *line.split("|")))


def reported(release):
    """Every answer to "is it Ready?" that was given about this release, with the reason and the message."""
    return [dict(zip(("at", "reported", "ready", "reason", "message"), s)) for s in STATUS if s[1] == release]


@check("the test service is signed with the release key, and only then are its images approved")
def _():
    LAB["replicas"] = until(two_replicas, "two replicas of the controller", 300)
    LAB["images"] = found = images()
    said = {version: sign(found[version]) for version in "ab"}
    decide("approved", *found.values())
    evidence("images.json").write_text(json.dumps(found, indent=1) + "\n")
    tenant(SPACE)
    return "; ".join(f"version {version}: {text}" for version, text in said.items())


@check("the signed version a rolls out: three Pods on three workers, and all of them run the approved digest")
def _():
    LAB["app"] = app = App(SPACE)
    app.register("active")
    spec = app.release(LAB["images"]["a"])
    started = time.monotonic()
    until(app.ready, "the first release")
    took = time.monotonic() - started
    pods = app.pods()
    running = {c["imageID"].split("@")[-1] for p in pods for c in p["status"]["containerStatuses"]}
    assert running == {LAB["images"]["a"].split("@")[-1]}, running
    assert len(pods) == len({p["spec"]["nodeName"] for p in pods}) == 3, [p["spec"]["nodeName"] for p in pods]
    LAB["requests"] = Requests(app, LAB["images"]["client"])
    LAB["status"] = Follow(note, "get", "applications.sanad.internal", app.name, "-n", SPACE, "--watch", "-o",
                           r'jsonpath={.status.release.id}|{.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Ready")].reason}'
                           r'|{.status.conditions[?(@.type=="Ready")].message}{"\n"}')
    until(lambda: LAB["requests"].since().get("a", 0) > 5, "the first answers", 30)
    table()
    evidence("release-a.yaml").write_text(yaml.safe_dump({"spec": spec, "status": app.live()["status"]}))
    return f"Ready after {took:.0f} s"


@check("a repeated reconcile changes nothing, not even after both replicas of the controller were replaced")
def _():
    app, before = LAB["app"], LAB["app"].settled()
    assert set(before) == {"Application", "Deployment", "Service", "PodDisruptionBudget"}, before
    kubectl("rollout", "restart", "deployment/application-controller", "-n", "platform-system")
    kubectl("rollout", "status", "deployment/application-controller", "-n", "platform-system", "--timeout=180s", timeout=200)
    now = until(lambda: (found := two_replicas()) and not set(found) & set(LAB["replicas"]) and found, "two new replicas and one leader", 120)

    def looks():
        """How often the leader has reconciled an app without an error, from its own metrics."""
        text = kubectl("get", "--raw", f"/api/v1/namespaces/platform-system/pods/{leader()}:8080/proxy/metrics")
        lines = [line for line in text.splitlines() if line.startswith("controller_runtime_reconcile_total{") and 'controller="application"' in line]
        return {line.split('result="')[1].split('"')[0]: int(float(line.split()[-1])) for line in lines}
    done = until(lambda: (n := looks()) and sum(n.values()) and n, "the new leader to look at the app", 60)
    time.sleep(10)
    assert not looks().get("error"), looks()
    assert app.versions() == before, f"{before} became {app.versions()}"
    LAB["replicas"] = now
    evidence("versions.json").write_text(json.dumps({"before and after": before, "reconciles of the new leader": looks()}, indent=1) + "\n")
    return f"the new leader looked {sum(done.values())} times, and all four objects kept their resourceVersion"


@check("a new version with FIXTURE_READY=false is never reported as Ready, and the old one answers every request")
def _():
    app, old = LAB["app"], LAB["app"].spec
    started = time.monotonic()
    LAB["bad"] = spec = app.release(LAB["images"]["b"], FIXTURE_READY="false")
    late = until(lambda: (c := app.condition("Degraded"))["reason"] == "DeadlineExceeded" and c, "Kubernetes to give up on the rollout", 420, 1)
    table()
    print(f"      Degraded: {late['message']}")
    said = reported(spec["release"]["id"])
    assert said and all(s["ready"] == "False" for s in said), said
    assert app.condition("Ready")["status"] == "False" and app.live()["status"]["release"]["id"] == spec["release"]["id"] != old["release"]["id"]
    asked = LAB["requests"].since(started)
    assert set(asked) == {"a"}, asked
    pods = {p["metadata"]["name"]: p["spec"]["containers"][0]["image"] == spec["image"] for p in app.pods()}
    assert sum(pods.values()) == 1 and len(pods) == 4, pods
    return f"{len(said)} reports in {time.monotonic() - started:.0f} s, none of them Ready; version a answered all {asked['a']} requests"


@check("the way out is another release: a version b that becomes ready replaces both")
def _():
    app, started = LAB["app"], time.monotonic()
    spec = app.release(LAB["images"]["b"])
    until(app.ready, "the better release")
    took = time.monotonic() - started
    until(lambda: LAB["requests"].answers[-1][1] == "b" and len(app.pods()) == 3, "version b to answer", 30)
    LAB["requests"].stop()
    LAB["status"].stop()
    table()
    first = LAB["requests"].answers[0][0]
    evidence("answers.json").write_text(json.dumps([(round(t - first, 3), v) for t, v in LAB["requests"].answers]) + "\n")
    evidence("reports.json").write_text(json.dumps([(round(t - first, 3), *rest) for t, *rest in STATUS], indent=1) + "\n")
    evidence("pods.json").write_text(json.dumps(objects("pods", "-n", SPACE), indent=1) + "\n")
    keep_log("controller.log")
    asked = LAB["requests"].since()
    assert set(asked) == {"a", "b"}, asked
    assert reported(spec["release"]["id"])[-1]["ready"] == "True" and not [s for s in reported(LAB["bad"]["release"]["id"]) if s["ready"] == "True"]
    return f"Ready after {took:.0f} s; in total {asked['a']} answers from a, {asked['b']} from b, and none missing"


@check("the tenant is gone again, and the images are no longer approved")
def _():
    kubectl("delete", "namespace", SPACE, "--timeout=180s")
    decide(None, *LAB["images"].values())
    assert len(objects("pods", *CONTROLLER)) == 2


if __name__ == "__main__":
    main()
