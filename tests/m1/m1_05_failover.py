#!/usr/bin/env python3
"""Package 1.5: two replicas of the application controller, and the leader fails (four minutes).

    lab/venv/bin/python tests/m1/m1_05_failover.py

Needs the lab, its registry, and `make controller`. An app with three real Pods gets new
releases, and each time something happens to the leader:

    killed   in the middle of the rollout, or before it has seen the release
    paused   for longer than its lease. It wakes up in the middle of a rollout, or after it
             has slept through a whole release, and it is then told to stop.

The other replica has to finish the rollout within 60 seconds and keep the lease. A leader
that wakes up needs up to ten seconds to notice that it leads no more, so for that time two
replicas work side by side. That must never bring back an earlier release. Meanwhile a
client asks the app five times a second.
"""
import json
import time

from lab import App, Changes, Requests, decide, images, keep_log, leader, leaders, node_of, signal, take_down, tenant, two_replicas, until
from lib import check, evidence, kubectl, main

SPACE, LIMIT = "m1-05", 60
LAB = {}


def finished(old, since):
    """Waits until the new release is reported as Ready. The other replica has to do that, in time and without a lost request."""
    until(LAB["app"].ready, "the rollout to be reported as Ready", LIMIT + 60)
    took = time.monotonic() - since
    holders = LAB["leaders"].since(since)
    assert len(holders) == 1 and not holders[0].startswith(old), f"{old} was the leader, and since then the lease went to {holders}"
    asked = LAB["requests"].since(since)
    assert None not in asked, f"{asked[None]} of {sum(asked.values())} requests had no answer"
    assert took <= LIMIT, f"it took {took:.0f} s"
    return f"Ready {took:.0f} s later by the other replica, and all {sum(asked.values())} requests were answered"


def in_rollout(spec):
    """True once the controller has reported the first new Pod of this release."""
    status = LAB["app"].live()["status"]
    return status["release"]["id"] == spec["release"]["id"] and status["rollout"]["updated"] >= 1


def back_to_two(old, since):
    """Waits for the old leader's next process, and then longer than a lease lasts, so that a dispute about it would show."""
    until(two_replicas, "two replicas again", 300)
    time.sleep(20)
    holders = LAB["leaders"].since(since)
    assert len(holders) == 1 and holders[0].startswith(leader()) and leader() != old, f"the lease went to {holders}"


@check("setup: a tenant, an app with three Pods, and two replicas on two workers")
def _():
    where = until(two_replicas, "two replicas", 300)
    LAB["images"] = found = images()
    decide("approved", *found.values())
    tenant(SPACE)
    LAB["app"] = app = App(SPACE)
    app.register("active")
    app.release(found["a"], FIXTURE_CASE="first")
    until(app.ready, "the first release")
    LAB["leaders"], LAB["requests"] = leaders(), Requests(app, found["client"])
    LAB["history"] = Changes("deployment", app.name, "-n", SPACE, path=r"{.spec.template.metadata.annotations.sanad\.internal/release-id}")
    until(lambda: LAB["requests"].since().get("a", 0) > 5 and LAB["history"].seen, "the first answers", 30)
    return ", ".join(f"{pod} on {node}" for pod, node in where.items())


@check("the leader is killed in the middle of a rollout, and the second replica finishes it")
def _():
    old = until(lambda: two_replicas() and leader(), "two replicas", 300)
    spec = LAB["app"].release(LAB["images"]["b"], FIXTURE_CASE="killed during", FIXTURE_READY_AFTER="4")
    until(lambda: in_rollout(spec), "the first new Pod", 30, 0.05)
    killed = time.monotonic()
    take_down(node_of(old))
    assert LAB["app"].condition("Ready")["status"] == "False", "the rollout was over before the kill"
    return finished(old, killed)


@check("the leader is killed right before a release arrives, and the second replica rolls it out")
def _():
    old = until(lambda: two_replicas() and leader(), "two replicas", 300)
    killed = time.monotonic()
    take_down(node_of(old))
    LAB["app"].release(LAB["images"]["a"], FIXTURE_CASE="killed before")
    return finished(old, killed)


@check("a paused leader wakes up in the middle of the rollout that the second replica has begun")
def _():
    old = until(lambda: two_replicas() and leader(), "two replicas", 300)
    node = node_of(old)
    paused = time.monotonic()
    signal(node, "STOP")
    try:
        spec = LAB["app"].release(LAB["images"]["b"], FIXTURE_CASE="woke up during", FIXTURE_READY_AFTER="4")
        until(lambda: in_rollout(spec), "the second replica to begin", LIMIT, 0.05)
        assert LAB["app"].condition("Ready")["status"] == "False", "the rollout was over before the old leader woke up"
    finally:
        signal(node, "CONT")
    slept = time.monotonic() - paused
    told = finished(old, paused)
    back_to_two(old, paused)
    return f"{told}; the pause lasted {slept:.0f} s"


@check("a paused leader sleeps through a whole release and is then told to stop: it changes nothing and leaves the lease alone")
def _():
    app = LAB["app"]
    old = until(lambda: two_replicas() and leader(), "two replicas", 300)
    node = node_of(old)
    spec = app.release(LAB["images"]["a"], FIXTURE_CASE="paused", FIXTURE_READY_AFTER="4")
    until(lambda: in_rollout(spec), "the first new Pod", 30, 0.05)
    paused = time.monotonic()
    signal(node, "STOP")
    try:
        told = finished(old, paused)
        app.release(LAB["images"]["b"], FIXTURE_CASE="while it slept")            # the old leader knows nothing of this one
        until(app.ready, "the next release")
        before = app.settled()
    finally:
        signal(node, "TERM")                                                       # it arrives when the process wakes up
        signal(node, "CONT")
    slept = time.monotonic() - paused
    back_to_two(old, paused)
    assert app.versions() == before, f"something was changed: {before} became {app.versions()}"
    return f"{told}; the pause lasted {slept:.0f} s"


@check("the app went from release to release and never back, and every request was answered by an approved version")
def _():
    app, asked = LAB["app"], LAB["requests"]
    for watch in ("requests", "leaders", "history"):
        LAB[watch].stop()
    first = asked.answers[0][0]
    evidence("answers.json").write_text(json.dumps([(round(t - first, 3), v) for t, v in asked.answers]) + "\n")
    for name in ("leaders", "history"):
        evidence(f"{name}.txt").write_text("".join(f"{t - first:8.3f} s  {value or 'nobody'}\n" for t, value in LAB[name].seen))
    evidence("app.json").write_text(json.dumps(app.live(), indent=1) + "\n")
    keep_log("controller.log")
    went = LAB["history"].since(0)
    assert went == app.releases, f"the releases were {app.releases}, and the Deployment had {went}"
    found = asked.since()
    assert set(found) == {"a", "b"}, found
    return f"{len(went)} releases; " + ", ".join(f"version {v}: {n} answers" for v, n in found.items())


@check("the tenant is gone again, and the images are no longer approved")
def _():
    kubectl("delete", "namespace", SPACE, "--timeout=180s")
    decide(None, *LAB["images"].values())


if __name__ == "__main__":
    main()
