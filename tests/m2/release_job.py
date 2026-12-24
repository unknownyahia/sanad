#!/usr/bin/env python3
"""A release job as a tenant would write it. Its only tool is sanad, and it knows nothing but the
JSON of the answers and the exit codes. m2_08_cli.py runs it, with nothing else on the PATH.

    release_job.py APP IMAGE NEXT_IMAGE        # SANAD_TENANT names the tenant

It brings an app into the cluster, changes it, sends a change that does not work, withdraws a
request, and waits until a maintainer has the app removed. For people it prints one JSON object
in each line.
"""
import json
import os
import subprocess
import sys
import time


def sanad(*args, spec=None, ends=0, seen=lambda answer: None):
    """Runs one command and returns its last answer. seen gets each answer as soon as it is there."""
    command = subprocess.Popen(["sanad", *args, "--output", "json"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    if spec:
        json.dump(spec, command.stdin)
    command.stdin.close()
    answer = None
    for line in command.stdout:
        answer = json.loads(line)
        seen(answer)
    if command.wait() != ends:
        tell("failed", command=args, exit_code=command.returncode, expected=ends, answer=answer)
        sys.exit(1)
    return answer


def tell(what, **more):
    print(json.dumps({"what": what, **more}), flush=True)


def follow(*args, **more):
    """Follows an operation, and asks for a review as soon as there is something to review."""
    states = []

    def seen(operation):
        if operation["state"] == "AwaitingApproval" and operation["state"] not in states:
            tell("please review", operation=operation["id"], link=operation["reviewUrl"])
        states.append(operation["state"])
    operation = sanad(*args, "--watch", seen=seen, **more)
    tell("ended" if operation["final"] else "still open", operation=operation["id"], state=operation["state"], reason=operation.get("reason"), states=states)
    return operation


def app(image, **variables):
    return {"name": name, "spec": {
        "image": image, "port": 8080, "scaling": {"mode": "fixed", "replicas": 2}, "disruption": {"minAvailable": 1},
        "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"cpu": "100m", "memory": "32Mi"}},
        "health": {"readinessPath": "/ready", "livenessPath": "/health", "startupPath": "/health"}, "config": {"nonSecret": variables}}}


name, image, next_image = sys.argv[1:]
here = ("--name", name)

# May this account do it, and does the platform take new work?
me = sanad("auth", "status")
assert "developer" in next(t["roles"] for t in me["tenants"] if t["name"] == os.environ["SANAD_TENANT"]), me
assert sanad("platform", "status")["writeMode"] == "open"

# Look first. A spec that the rules refuse ends with 5, and the answer names the field.
bad = app("docker.io/library/nginx@sha256:" + "1" * 64)
refused = sanad("app", "plan", "--file", "-", spec=bad, ends=5)
assert [f["field"] for f in refused["findings"] if f["blocking"]] == ["spec.image"], refused
plan = sanad("app", "plan", "--file", "-", spec=app(image))
assert plan["requested"]["withinQuota"] and not [f for f in plan["findings"] if f["blocking"]], plan

first = follow("app", "create", "--file", "-", spec=app(image))
now = sanad("app", "status", *here)
assert first["state"] == "Ready" and now["health"]["status"] == "Ready" and now["servingRelease"] == now["desiredRelease"] == first["releaseId"], (first, now)

second = follow("app", "update", "--file", "-", spec=app(next_image, COLOUR="green"))
assert second["state"] == "Ready" and sanad("app", "status", *here)["servingRelease"] == second["releaseId"], second

# This one never becomes ready. The job stops waiting after a while, and the last release goes on serving.
broken = follow("app", "update", "--file", "-", "--timeout", "45s", spec=app(next_image, FIXTURE_READY="false"), ends=9)
now = sanad("app", "status", *here)
assert not broken["final"] and now["desiredRelease"] == broken["releaseId"] and now["servingRelease"] == second["releaseId"], (broken, now)
again = sanad("app", "update", "--file", "-", spec=app(image), ends=6)
assert again["code"] == "app_operation_in_progress" and again["operationId"] == broken["id"], again
assert sanad("operation", "close", broken["id"], "--comment", "it does not work", ends=3)["code"] == "forbidden"         # only a maintainer may do that now
tell("please close", operation=broken["id"])
broken = follow("operation", "get", broken["id"], ends=8)
assert (broken["state"], broken["reason"]) == ("Degraded", "closed_by_maintainer"), broken

third = follow("app", "update", "--file", "-", spec=app(image))
releases = sanad("app", "history", *here)["items"]
assert [(r["id"], r["rollbackEligible"]) for r in releases] == [        # the newest one is in force already
    (third["releaseId"], False), (broken["releaseId"], False), (second["releaseId"], True), (first["releaseId"], True)], releases

# A request that nobody has approved can be withdrawn.
other = sanad("app", "create", "--name", name + "-2", "--file", "-", spec={"spec": app(image)["spec"]})
other = sanad("operation", "close", other["id"], "--comment", "not needed any more")
other = sanad("operation", "get", other["id"], "--watch", "--timeout", "1m", ends=8)
assert (other["state"], other["reason"]) == ("Cancelled", "withdrawn"), other

assert sanad("operation", "list", "--open")["items"] == []
assert sanad("app", "decommission", *here, "--confirm", name, ends=3)["code"] == "forbidden"
tell("please remove", app=name)
wanted = None
while not wanted:
    time.sleep(1)
    wanted = sanad("operation", "list", "--open", *here)["items"]
gone = follow("operation", "get", wanted[0]["id"])
now = sanad("app", "status", *here)
assert gone["state"] == "Deleted" and (now["lifecycleState"], now["health"]["status"]) == ("retired", "Deleted"), (gone, now)

# Every operation keeps its own story, from the request to its last state.
for operation in (first, second, broken, third, other, gone):
    own = sanad("operation", "get", operation["id"])["events"]
    assert [e["sequence"] for e in own] == list(range(1, len(own) + 1)), own
    assert own[0]["toState"] == "Accepted" and own[-1]["toState"] == operation["state"], own
tell("done", releases=[r["id"] for r in releases])
