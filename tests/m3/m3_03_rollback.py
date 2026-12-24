#!/usr/bin/env python3
"""Package 3.3: a rollback is a new release from a verified one.

    tests/m3/m3_03_rollback.py         # about five minutes

Needs the lab, its services and `make controller`. The checks run the platform's processes on
this computer. Dana asks for changes with sanad, and Mona approves them in the forge.
"""
import json
import time

from common import Requests, lab, revoke, said
import forge
from images import Image
from lib import check, evidence, main, until

NOWHERE = "rel-00000000-0000-4000-8000-000000000000"


def history(app="web"):
    """release -> can it be restored?"""
    return {r["id"]: r["rollbackEligible"] for r in dana.sanad("app", "history", "--name", app)["items"]}


def back(release, app="web", **more):
    return dana.sanad("app", "rollback", "--name", app, "--revision", release, **more)


def finished(operation, tenant=None):
    (tenant or alpha).approve(operation)
    return (tenant or alpha).reach(operation, "Ready")["releaseId"]


def fingerprint(release):
    return platform.operator("SELECT spec_fingerprint, spec FROM platform.operations WHERE release_id = %s", release)[0]


@check("setup: an app whose first release is Ready, and one of another tenant")
def _():
    global platform, alpha, beta, dana, mona, first, theirs, asked, images
    lab.build("sanad")
    platform = lab.Platform("m3_03")
    alpha, beta = platform.tenant("rb-alpha"), platform.tenant("rb-beta")
    platform.start()
    dana, mona = (lab.Terminal(name, platform.data, alpha.name) for name in ("dana", "mona"))
    dana.login(), mona.login()
    images = {name: Image(name, like="a") for name in ("one", "two", "three")}
    a, b = alpha.create("web", images["one"], replicas=3, FIXTURE_LEVEL=1), beta.create("web", images["one"], replicas=1)
    first, theirs = finished(a), finished(b, beta)
    asked = Requests(alpha, "web")


@check("a release that never becomes Ready: the rollback is refused until its operation is closed, and then reaches Ready")
def _():
    global bad, restored
    started = time.monotonic()
    operation = alpha.change("web", images["two"], replicas=3, FIXTURE_LEVEL=2, FIXTURE_READY="false")
    alpha.approve(operation)
    alpha.reach(operation, "Progressing")
    bad = f"rel-{operation}"
    refused = back(first, ends=6)
    assert (refused["code"], refused["operationId"]) == ("app_operation_in_progress", operation), refused
    waiting = until(lambda: any(p["metadata"]["annotations"]["sanad.internal/release-id"] == bad for p in alpha.pods("web")), "a Pod of the bad release", 60)
    assert waiting and alpha.app("web")["servingRelease"] == first
    assert history() == {bad: False, first: True}, history()
    mona.sanad("operation", "close", operation, "--comment", "It never becomes ready")
    ended = until(lambda: (now := alpha.operation(operation))["final"] and now, "the operation to end", 60)
    assert (ended["state"], ended["reason"]) == ("Degraded", "closed_by_maintainer"), ended
    asks = back(first)
    assert asks["type"] == "rollback" and asks["state"] == "Accepted", asks
    alpha.reach(asks["id"], "AwaitingApproval")
    time.sleep(5)                                       # nothing happens without a review
    assert alpha.app("web")["desiredRelease"] == bad and alpha.operation(asks["id"])["state"] == "AwaitingApproval"
    restored = finished(asks["id"])
    assert restored not in (first, bad) and fingerprint(restored) == fingerprint(first) != fingerprint(bad)
    pods = alpha.pods("web")
    assert {p["metadata"]["annotations"]["sanad.internal/release-id"] for p in pods} == {restored} and len(pods) == 3
    assert {e["name"]: e.get("value") for e in pods[0]["spec"]["containers"][0]["env"]} == {"FIXTURE_LEVEL": "1"}
    app = alpha.app("web")
    assert app["desiredRelease"] == app["servingRelease"] == restored and app["health"]["status"] == "Ready", app
    answers = asked.since(started)
    assert set(answers) == {"a"}, answers
    evidence("history.txt").write_text(said(dana, "app", "history", "--name", "web"))
    return f"it ended as {ended['state']}. {answers['a']} requests meanwhile and none without an answer"


@check("the audit trail names who asked, who approved, and which release was restored")
def _():
    assert history() == {restored: False, bad: False, first: True}, history()
    operation = alpha.operation(restored.removeprefix("rel-"))
    assert (operation["type"], operation["requestedBy"], operation["reviewedBy"]) == ("rollback", "dana", "mona") and operation["mergeCommit"], operation
    record = platform.journal.ledger
    record.refresh()
    entry = record.read(f"merges/{alpha.name}/{operation['id']}.json")
    assert (entry["type"], entry["base_release"], entry["spec_fingerprint"]) == ("rollback", bad, fingerprint(first)[0]), entry


@check("only a release of this app that was Ready can be restored, and a foreign one looks like an unknown one")
def _():
    other = finished(alpha.create("other", images["two"], replicas=1))      # it is removed later, while its image is still allowed
    answers = {}
    for what, release in {"failed": bad, "another app's": other, "another tenant's": theirs, "unknown": NOWHERE}.items():
        found = back(release, ends=5)
        assert found["code"] == "rollback_ineligible", (what, found)
        answers[what] = {k: v for k, v in found.items() if k not in ("correlationId", "instance")}
    assert answers["another tenant's"] == answers["unknown"] == answers["another app's"], answers


@check("the rules of today count: a release that no longer fits the tenant's quota is refused before anybody reviews it")
def _():
    platform.operator("UPDATE platform.tenants SET quota_pods = 2 WHERE id = %s", alpha.id)
    try:
        found = back(first, ends=5)
    finally:
        platform.operator("UPDATE platform.tenants SET quota_pods = 30 WHERE id = %s", alpha.id)
    assert found["code"] == "rollback_ineligible" and "2 Pods" in found["violations"][0]["message"], found
    return f"{found['detail']} {found['violations'][0]['field']}: {found['violations'][0]['message']}"


@check("the registry has lost the image: the approved rollback waits, says why, and goes on when the image is back")
def _():
    images["one"].lose(whole=True)
    try:
        operation = back(first)["id"]
        alpha.approve(operation)
        found = alpha.reach(operation, "AwaitingApproval", "image_unverified")
    finally:
        images["one"].find()
    again = finished(operation)
    assert fingerprint(again) == fingerprint(first)
    return found["message"]


@check("a revoked image: the history no longer offers the release, and a rollback is refused at once, or before the merge")
def _():
    base = finished(alpha.change("web", images["three"], replicas=3, FIXTURE_LEVEL=3))
    assert history()[first] is True
    late = back(first)["id"]
    alpha.reach(late, "AwaitingApproval")
    revoke(platform, images["one"], "A test of package 3.3")
    alpha.approve(late)
    alpha.reach(late, "Failed", "image_revoked")
    assert not any(history().values()), history()
    found = back(first, ends=5)
    assert found["code"] == "rollback_ineligible" and "this image was revoked" in json.dumps(found["violations"]), found
    assert dana.sanad("app", "status", "--name", "web")["desiredRelease"] == base


@check("a removed app cannot be rolled back")
def _():
    operation = alpha.decommission("other")
    alpha.approve(operation)
    alpha.reach(operation, "Deleted")
    release = next(r for r in history("other") if r != f"rel-{operation}")
    assert back(release, "other", ends=6)["code"] == "lifecycle_conflict" and not any(history("other").values())


@check("every request of the whole run was answered")
def _():
    asked.stop()
    answers = asked.since()
    assert set(answers) == {"a"}, answers
    return f"{answers['a']} requests"


if __name__ == "__main__":
    main()
