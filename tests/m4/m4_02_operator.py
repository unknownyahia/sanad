#!/usr/bin/env python3
"""Package 4.2: stopping and reopening, an emergency change, tenants, quotas, revocations, and the record of all that.

    tests/m4/m4_02_operator.py       # needs `make lab`, `make services` and `make controller`, about ten minutes

The first half follows the runbooks word for word. steps() takes the commands out of
docs/runbooks, and they run in a shell as they stand there. Only the names of the lab's tenants
are replaced by those of this run, which has a platform, a journal and a recovery store of its own.
"""
import json
import os
import re
import time

from shell import Window, follow, lab, lib, somebody, steps         # first: it makes the other helpers importable
from common import Requests
from images import Image
from lab import cut_everywhere, forge, journals, people
from lib import check, evidence, kubectl, until

MERGE = (journals.PLACES["before-merge"], 1)


def full(name):
    """The name that Keycloak has for somebody, and that the record shows."""
    return f"{name.capitalize()} Lab"


def known_as(name):
    """The journal's ID of somebody. It keeps the name that it heard first, at a sign-in or in the file of a tenant."""
    return platform.operator("SELECT id::text FROM platform.principals WHERE name = ANY (%s)", [name, full(name)])[0][0]


def mode():
    return dict(zip(("mode", "reason"), platform.operator("SELECT write_mode, mode_reason FROM platform.platform_state")[0]))


def in_cluster(app, tenant=None):
    return json.loads((tenant or alpha).kubectl("get", "applications.sanad.internal", app, "-o", "json"))["spec"]


def pushes(name, tenant):
    """Whether somebody can bring a commit to main without a proposal."""
    tenant.forge.fetch()
    main = tenant.forge.main()
    commit = tenant.forge.local.commit(tenant.forge.local.git("rev-parse", main + "^{tree}"), [main], f"{name} tries it\n", name, int(time.time()))
    return tenant.forge.push(name, f"{commit}:refs/heads/main", check=False).returncode == 0


def protection(tenant):
    """The rule on main, and everybody's rights, as the forge has them now."""
    [rule] = forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{tenant.forge.repo}/branch_protections")).json
    rights = {m["login"]: forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{tenant.forge.repo}/collaborators/{m['login']}/permission")).json["permission"]
              for m in forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{tenant.forge.repo}/collaborators")).json}
    return {k: v for k, v in rule.items() if k not in ("created_at", "updated_at")}, rights


@check("only the people on the operator's list may use the commands, from their next request on")
def _():
    global platform, alpha, beta, vera, dana, mona, rita, image, line, asks, before
    lab.build("sanad", "tenant-setup")
    people.create("vera", people.administrator())
    platform = lab.Platform("m4_02")
    platform.data.mkdir(parents=True, exist_ok=True)
    line = cut_everywhere(platform.journal)
    store = f"git://{line.address('store')}"
    platform.start(forge=f"http://{line.address('forge')}", ledger=f"{store}/ledger.git", mirrors=f"{store}/mirrors")
    (_, alpha), (_, beta) = platform.onboard("op-alpha"), platform.onboard("op-beta")
    image = {name: Image(name, like=like) for name, like in (("web", "a"), ("web-2", "b"), ("api", "a"), ("old", "a"), ("bad", "a"))}
    vera, dana, mona, rita = (somebody(platform, name, alpha) for name in ("vera", "dana", "mona", "rita"))
    for who in (vera, dana):
        who.login()
        assert who.sanad("admin", "status", ends=3)["code"] == "forbidden"
    follow('make administrators NAMES="vera"', vera)
    assert vera.sanad("admin", "status")["mode"] == "open"
    dana.sanad("admin", "restrict", "--comment", "x", ends=3)
    assert "1 administrators more and 1 less" in follow('make administrators NAMES="rita"', vera)
    vera.sanad("admin", "status", ends=3)
    follow('make administrators NAMES="vera"', vera)
    assert "nothing to change" in follow('make administrators NAMES="vera"', vera)

    first = [(alpha, alpha.create("web", image["web"])), (alpha, alpha.create("old", image["old"]))]
    for tenant, operation in first:
        tenant.approve(operation)
    for tenant, operation in first:
        tenant.reach(operation, "Ready")
    gone = alpha.decommission("old")
    alpha.approve(gone)
    alpha.reach(gone, "Deleted")
    asks = Requests(alpha, "web")
    before = protection(alpha)


@check("by the runbook, the platform stops: what has begun comes to its end, nothing new begins, and the apps go on")
def _():
    global approved, unprepared, stopped_at
    stop, trace, *_ = steps("stop-and-reopen")
    under_way, approved = alpha.change("web", image["web-2"]), alpha.create("api", image["api"])
    alpha.reach(under_way, "AwaitingApproval"), alpha.reach(approved, "AwaitingApproval")
    platform.git_worker.stop()
    unprepared = beta.create("late", image["api"])                              # nobody makes its proposal before the pause
    platform.merge_service.stop()
    alpha.approve(under_way)
    line.start(platform.merge_service, MERGE, "freeze")
    until(line.acted.is_set, "the merge to be on its way", 60, 0.1)
    window, stopped_at = Window(stop, vera), time.monotonic()
    window.says("1 merges and 0 proposals from before the pause")
    time.sleep(3)
    assert window.process.poll() is None, "the command did not wait for the merge"
    line.release()
    window.says("nothing from before the pause", 90)
    window.ends()
    platform.git_worker.start()

    alpha.reach(under_way, "Ready")                                             # it had merged, so it goes on to its end
    alpha.approve(approved)
    alpha.reach(approved, "AwaitingApproval", "restricted_mode")
    status, answer = dana_asks("web", "changes", {"baseRelease": f"rel-{under_way}", "spec": lab.wanted(image["web"])})
    assert (status, answer["code"]) == (503, "restricted_mode"), answer
    status, answer = dana_asks("web", "rollback", {"baseRelease": f"rel-{under_way}", "targetRelease": alpha.developer.call("GET", alpha.path("web", "releases"))[1]["items"][-1]["id"]})
    assert (status, answer["code"]) == (503, "restricted_mode"), answer
    victim = alpha.pods("web")[0]["metadata"]["name"]
    alpha.kubectl("delete", "pod", victim)
    until(lambda: len([p for p in alpha.pods("web") if any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))]) == 2, "the deleted Pod to be replaced")
    time.sleep(10)
    assert beta.operation(unprepared)["state"] == "Accepted" and alpha.operation(approved)["state"] == "AwaitingApproval"
    said = follow(trace, vera)
    assert approved in said and unprepared in said and "2 operations are open" in said, said
    return "the merge that was on its way ended as Ready"


def dana_asks(app, what, body):
    return alpha.developer.request(alpha.path(app, what), body)


@check("by the runbook, the platform opens again, and everything that waited goes on by itself")
def _():
    *_, status, reopen, trace = steps("stop-and-reopen")
    assert "nothing from before the pause" in follow(status, vera)
    assert follow(reopen, vera).startswith("Open:")
    alpha.reach(approved, "Ready")
    beta.approve(unprepared)
    beta.reach(unprepared, "Ready")
    assert "No operation is open" in follow(trace, vera)
    lost = asks.since(stopped_at)
    assert set(lost) == {"a", "b"}, f"the app did not answer every time: {lost}"
    return f"{sum(lost.values())} requests to the app meanwhile, and all were answered"


@check("by the runbook, one person changes main in an emergency, and nobody else can")
def _():
    global emergency, stranger, waiting
    restrict, give, change, *_ = steps("emergency-change")
    assert not pushes("mona", alpha) and not pushes("rita", alpha)
    refused = Window(give, vera)
    assert "Pause it first" in refused.ends(2)                                  # make's own exit code
    first = alpha.create("waits", image["api"])
    alpha.approve(first)
    alpha.reach(first, "Ready")
    waiting = alpha.change("waits", image["web"])
    alpha.reach(waiting, "AwaitingApproval")
    follow(restrict, vera)
    alpha.approve(waiting)                                                      # with an open platform, this would merge now
    emergency = Window(give, vera)
    address = emergency.says(r"git clone (http://mona@\S+)")[1]
    assert alpha.forge.repo in address, address
    emergency.says("press Enter")

    # The platform stays closed, and the rule still holds for everybody else.
    closed = vera.sanad("admin", "open", "--comment", "x", ends=6)
    assert closed["code"] == "write_mode_conflict" and "mona has emergency access" in closed["detail"], closed
    assert "somebody has emergency access" in Window(give, vera).ends(2).lower()
    assert not pushes("rita", alpha) and not pushes("dana", alpha) and not pushes("mona", beta)
    number = platform.journal.state(waiting)["number"]
    assert not forge.api("mona", "POST", f"/repos/{alpha.forge.repo}/pulls/{number}/merge", {"Do": "merge"}).ok, "somebody merged a proposal past the merge service"

    started = time.monotonic()
    follow(change, mona, folder=mona.home, **{"http://mona@127.0.0.1:3000/OWNER/apps.git": address})
    until(lambda: in_cluster("web")["scaling"]["replicas"] == 3, "the change to be in the cluster", 180, 0.5)
    took = time.monotonic() - started
    alpha.health("web", "Degraded", "outside_change")
    alpha.forge.fetch()
    stranger = alpha.forge.main()
    assert "Give web three Pods" in alpha.forge.local.git("log", "-1", "--format=%an %s", stranger) and alpha.operation(waiting)["state"] == "AwaitingApproval"
    return f"{took:.0f} s from the clone to the cluster"


@check("nobody is above the rules of the cluster, on this way either: no removed app comes back, and no image that is not approved")
def _():
    folder = mona.home / "emergency"
    versions = [alpha.forge.local.git("show", f"{commit}:apps/old.yaml", check=False).stdout for commit in alpha.forge.local.git("log", "--format=%H", stranger, "--", "apps/old.yaml").split()]
    (folder / "apps" / "old.yaml").write_text(next(text for text in versions if "state: Active" in text))
    api = (folder / "apps" / "api.yaml").read_text()
    (folder / "apps" / "api.yaml").write_text(re.sub(r"sha256:[0-9a-f]{64}", f"sha256:{image['bad'].digest}", re.sub(r"id: rel-\S+", f"id: rel-{lab.uuid7()}", api)))
    follow('git commit -qam "Bring back an app that was removed, and an image that nobody has approved"\ngit push -q', mona, folder=folder)
    alpha.forge.fetch()
    now = alpha.forge.main()

    def refusals():
        found = json.loads(kubectl("get", "applications.argoproj.io", f"tenant-{alpha.name}", "-n", "argocd", "-o", "json"))["status"].get("operationState", {})
        assert (found.get("syncResult") or {}).get("revision") == now, found.get("message")
        return {r["name"]: r.get("message", "") for r in found["syncResult"].get("resources", []) if r.get("status") not in ("Synced", "Pruned")}
    said = until(lambda: len(refusals()) >= 2 and refusals(), "both refusals", 180)
    evidence("refusals.json").write_text(json.dumps(said, indent=1))
    assert ("retired" in said["old"] or "cannot return" in said["old"]) and "not approved" in said["api"], said
    assert in_cluster("api")["image"] == image["api"].reference and alpha.pods("old") == [], "the cluster has taken it"
    assert in_cluster("web")["scaling"]["replicas"] == 3                        # the change that the rules allow is still there


@check("by the runbook, the access ends, main gets its last approved content back, and the platform opens")
def _():
    *_, back, reopen, update, record = steps("emergency-change")
    emergency.process.stdin.write("\n")
    assert "Nobody has emergency access" in emergency.ends()
    assert not pushes("mona", alpha) and protection(alpha) == before, f"the protection of main is not what it was: {before}, {protection(alpha)}"
    until(lambda: [o["kind"] for o in vera.sanad("admin", "status")["obstacles"]] == ["outside_change"], "only the change of main to be in the way", 30)
    assert f"main of {alpha.name}" in vera.sanad("admin", "open", "--comment", "x", ends=6)["detail"]
    assert "holds the content of the last merge again" in follow(back, vera)
    alpha.forge.fetch()
    now, last = alpha.forge.main(), platform.operator("SELECT merge_commit FROM platform.last_merge WHERE tenant_id = %s", alpha.id)[0][0]
    tree = lambda commit: alpha.forge.local.git("rev-parse", commit + "^{tree}")
    assert tree(now) == tree(last) and alpha.forge.local.git("merge-base", "--is-ancestor", stranger, now, check=False).returncode == 0, "the history has lost the emergency change"
    assert protection(alpha) == before and not pushes(forge.OPERATOR, alpha), "somebody can still push to main"
    assert "already" in follow(back, vera)

    def opens():                                                                # the runbook says to repeat it
        window = Window(reopen, vera)
        until(lambda: window.process.poll() is not None, "sanad", 30, 0.1)
        return window.process.returncode == 0
    until(opens, "the platform to open", 30, 1)
    alpha.health("web", "Ready", timeout=180)
    assert in_cluster("web")["scaling"]["replicas"] == 2
    alpha.reach(waiting, "Ready")                                               # somebody had approved it during the pause

    (dana.home / "web.yaml").write_text(json.dumps({"name": "web", "spec": lab.wanted(image["web-2"], replicas=3)}))
    window = Window(update, dana, folder=dana.home)
    operation = window.says(r"Operation +(\S+)")[1]
    alpha.approve(operation)
    window.ends(timeout=180)
    assert len(alpha.pods("web")) == 3
    said = follow(record, vera)
    assert all(part in said for part in ("emergency access added", "emergency access changed", "mona", "web writes wrong invoices", "outsideCommit", "main is as it was")), said


@check("an access ends when its time is over, also if the command was killed before")
def _():
    give, end = steps("emergency-change")[1], steps("emergency-change")[3]
    vera.sanad("admin", "restrict", "--comment", "an access that nobody ends")
    one = Window(give.replace("MINUTES=30", "MINUTES=1"), vera)
    one.says("press Enter")
    assert pushes("mona", alpha)
    assert "Nobody has emergency access" in one.ends(timeout=90) and not pushes("mona", alpha)
    follow(steps("emergency-change")[4], vera)

    two = Window(give, vera)
    two.says("press Enter")
    os.killpg(two.process.pid, 9)
    two.process.wait(10)
    assert pushes("mona", alpha)
    expired = lambda: follow("lab/bin/emergency -forge http://127.0.0.1:3000 -forge-token-file lab/secrets/forge/platform-operator.token "
                             "-database $JOURNAL -database-password-file lab/secrets/journal/operator -end-expired", vera)      # `make platform` runs this
    assert expired().strip() == "" and pushes("mona", alpha), "it took a right back before its time was over"
    with lab.owner(platform.journal) as db:
        db.execute("UPDATE platform.emergency_access SET given_at = given_at - interval '1 hour', expires_at = given_at - interval '10 minutes' WHERE ended_at IS NULL")
    assert "had expired" in expired() and not pushes("mona", alpha) and protection(alpha) == before

    three = Window(give, vera)
    three.says("press Enter")
    os.killpg(three.process.pid, 9)
    three.process.wait(10)
    assert "Nobody has emergency access" in follow(end, vera) and not pushes("mona", alpha)
    assert "Nobody had emergency access" in follow(end, vera)
    follow(steps("emergency-change")[4], vera)
    until(lambda: vera.start("admin", "open", "--comment", "it is over").wait(30) == 0, "the platform to open", 30, 1)


@check("a merge past the platform's checks stops everything, and put-back undoes it and brings the rule back")
def _():
    operation = alpha.change("web", image["web"])
    alpha.reach(operation, "AwaitingApproval")
    platform.merge_service.stop()
    alpha.approve(operation)
    line.start(platform.merge_service, MERGE, "freeze")
    until(line.acted.is_set, "the merge to be on its way", 60, 0.1)
    forge.must(forge.api(forge.OPERATOR, "DELETE", f"/repos/{alpha.forge.repo}/branch_protections/%7Bmain%7D"))
    assert pushes(forge.OPERATOR, alpha)
    line.release()
    until(lambda: mode()["mode"] == "restricted", "the platform to stop itself", 90, 0.2)
    alpha.reach(operation, "ReconciliationRequired", "outside_change")
    shown = vera.sanad("admin", "status")
    assert shown["changedBy"] == "merge-service" and "was not validated" in shown["comment"], shown
    vera.sanad("admin", "open", "--comment", "x", ends=6)
    follow(steps("emergency-change")[4], vera)
    assert protection(alpha) == before
    until(lambda: vera.start("admin", "open", "--comment", "the merge is undone").wait(30) == 0, "the platform to open", 30, 1)
    alpha.reach(operation, "AwaitingApproval", "proposal_changed")
    dana.sanad("operation", "close", operation, "--comment", "its proposal is closed")
    again = alpha.change("web", image["web"])
    alpha.approve(again)
    alpha.reach(again, "Ready")
    return shown["comment"].split(" holds")[0]


@check("a quota counts for new requests at once, and is in the cluster a moment later")
def _():
    fits = lambda: beta.developer.call("POST", f"/v1/tenants/{beta.name}/previews", {"name": "big", "spec": lab.wanted(image["api"], replicas=12)})[1]["requested"]["withinQuota"]
    assert fits()
    started = time.monotonic()
    done = vera.sanad("admin", "quota", beta.name, "--pods", "9", "--cpu", "2", "--memory", "4Gi", "--watch")
    took = time.monotonic() - started
    hard = json.loads(beta.kubectl("get", "resourcequota", "tenant-quota", "-o", "json"))["spec"]["hard"]
    assert done["quotaInForce"] and (hard["pods"], hard["requests.cpu"], hard["limits.cpu"], hard["requests.memory"], hard["services"]) == ("9", "2", "4", "4Gi", "20"), (done, hard)
    assert not fits() and beta.app("late")["health"]["status"] == "Ready"
    assert vera.sanad("admin", "quota", "nobody", "--pods", "9", "--cpu", "2", "--memory", "4Gi", ends=4)["code"] == "not_found"
    # The file of the tenant names no quota, so it leaves this one alone.
    platform.onboard("op-beta")
    assert json.loads(beta.kubectl("get", "resourcequota", "tenant-quota", "-o", "json"))["spec"]["hard"]["pods"] == "9"
    return f"{took:.1f} s until the cluster had it"


@check("a tenant is wanted through the API, and the operator's command sets it up with that quota")
def _():
    name = f"op-gamma-{forge.RUN}"
    wanted = vera.sanad("admin", "add-tenant", name, "--pods", "7", "--cpu", "1", "--memory", "2Gi")
    assert wanted["status"] == "Provisioning" and "make tenant" in wanted["reason"], wanted
    assert kubectl("get", "namespace", name, "--ignore-not-found") == ""
    assert vera.sanad("admin", "add-tenant", "argocd", "--pods", "7", "--cpu", "1", "--memory", "2Gi", ends=5)["violations"][0]["field"] == "name"
    _, gamma = platform.onboard("op-gamma")
    [found] = [t for t in vera.sanad("admin", "tenants")["items"] if t["name"] == name]
    hard = json.loads(gamma.kubectl("get", "resourcequota", "tenant-quota", "-o", "json"))["spec"]["hard"]
    assert found == {"name": name, "status": "Active", "quota": {"pods": 7, "cpuMillicores": 1000, "memoryMebibytes": 2048}, "quotaInForce": True} and hard["pods"] == "7", (found, hard)
    operation = gamma.create("first", image["api"])
    gamma.approve(operation)
    gamma.reach(operation, "Ready")


@check("a revoked image is refused at once, and in the ledger and the cluster as soon as the recovery store answers")
def _():
    bad = image["api"]
    line.away.add("store")
    revoke = ("admin", "revoke", bad.reference, "--comment", "it sends passwords away", "--confirm", bad.digest[:12])
    asked = vera.sanad(*revoke)
    assert not asked["inForce"] and {a["application"] for a in asked["applications"]} == {"api", "late", "first"}, asked
    status, answer = alpha.developer.request(alpha.path(), {"name": "another", "spec": lab.wanted(bad)})
    assert (status, answer["code"]) == (422, "policy_denied"), answer
    vera.sanad(*revoke, "--watch", "--timeout", "8s", ends=9)
    listed = lambda: (json.loads(kubectl("get", "configmap", "image-decisions", "-n", "platform-system", "-o", "json")).get("data") or {}).get(bad.digest)
    assert listed() == "approved"
    line.away.clear()
    started = time.monotonic()
    assert vera.sanad(*revoke, "--watch")["inForce"] and listed() == "revoked"
    took = time.monotonic() - started
    record = json.loads(lab.run("git", "-C", platform.journal.store / "ledger.git", "show", f"main:images/{bad.digest}.json"))
    assert (record["state"], record["reason"], record["by"]) == ("revoked", "it sends passwords away", known_as("vera")), record
    beta.kubectl("delete", "pod", beta.pods("late")[0]["metadata"]["name"])
    beta.health("late", "Degraded", "image_revoked", 120)
    [shown] = [r for r in vera.sanad("admin", "revocations")["items"] if r["image"].endswith(bad.digest)]
    assert shown["revokedBy"] == full("vera") and shown["inForce"], shown
    return f"in force {took:.0f} s after the store was back"


@check("the record has every change with who made it and why, and nobody can edit it")
def _():
    said, page = [], ()
    while page is not None:
        answer = vera.sanad("admin", "changes", "--limit", "20", *page)
        said += answer["items"]
        page = ("--cursor", answer["nextCursor"]) if answer.get("nextCursor") else None
    stored = platform.operator("SELECT number FROM platform.operator_events ORDER BY number DESC")
    assert [e["number"] for e in said] == [n for n, in stored], (len(said), len(stored))
    who = lambda kind, change=None: {e["actor"] for e in said if e["kind"] == kind and change in (None, e["change"])}
    # The tests of this run have written some rows themselves, as the owner of the database or with the operator's login.
    assert who("image", "added") == {full("vera")} and full("vera") in who("platform") and "merge-service" in who("platform") and who("administrator") == {"operator"}, {k: who(k) for k in ("image", "platform", "administrator")}
    modes = [(e["actor"], e["after"].get("writeMode"), e.get("comment")) for e in reversed(said) if e["kind"] == "platform" and "writeMode" in e["after"]]
    assert all(comment for actor, _, comment in modes if actor == full("vera")) and [m for _, m, _ in modes[-2:]] == ["restricted", "open"], modes
    [quota] = [e for e in said if e["kind"] == "tenant" and e.get("tenant") == beta.name and e["after"].get("quotaPods") == 9]
    assert quota["actor"] == full("vera") and quota["before"]["quotaPods"] == 30, quota
    tried = 0
    for process in journals.LOGINS:
        for statement in ("UPDATE platform.operator_events SET actor = 'nobody'", "DELETE FROM platform.operator_events", "TRUNCATE platform.operator_events",
                          "INSERT INTO platform.operator_events (kind, change, before, after, actor) VALUES ('platform', 'changed', '{}', '{}', 'nobody')"):
            tried += refused(process, statement)
    # Whoever broke into the API could still not do these things by themselves.
    for statement in ("UPDATE platform.platform_state SET write_mode = 'open'", "UPDATE platform.tenants SET quota_pods = 1", "INSERT INTO platform.administrators SELECT id FROM platform.principals",
                      "INSERT INTO platform.memberships SELECT tenant_id, principal_id, 'maintainer' FROM platform.memberships", "DELETE FROM platform.revoked_images",
                      f"SELECT platform.give_emergency_access('{alpha.id}', '{known_as('dana')}', 'x', '1 hour')", "SELECT platform.end_emergency_access(id) FROM platform.tenants",
                      f"SELECT platform.set_write_mode('restricted', '{known_as('dana')}', 'x')"):
        tried += refused("api", statement)
    return f"{len(said)} changes, and {tried} attempts to change them or to get around them"


def refused(process, statement):
    try:
        platform.journal.sql(process, statement)
    except lab.psycopg.Error as error:
        assert error.sqlstate in ("42501", "P0001", "23514") or "append-only" in str(error), (process, statement, error)
        return 1
    raise AssertionError(f"{process} may do this: {statement}")


@check("no output holds a password or a token, and no process has crashed")
def _():
    text = "".join(file.read_text() for file in lib.EVIDENCE.glob("*") if file.suffix in (".log", ".txt", ".json"))
    hidden = [forge.key(name.name) for name in forge.KEYS.iterdir()] + [lib.secret("forge-admin"), lib.secret("database")] + [journals.password(p) for p in journals.LOGINS]
    hidden += [json.loads(who.session.read_text())["accessToken"] for who in (vera, dana)]
    assert not [1 for one in hidden if one in text], "a secret is in the output"
    crashed = [line for line in text.splitlines() if line.startswith(("panic:", "fatal error:"))]
    assert not crashed, crashed


if __name__ == "__main__":
    lib.main()
