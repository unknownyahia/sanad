#!/usr/bin/env python3
"""Package 5.4: an upgrade from the version of M3 to this one, with running apps.

    tests/m5/m5_04_upgrade.py       # about 40 minutes. The lab makes room meanwhile

Makes a second lab from the last commit of M3 and lets both teams work with it. Then the same folder
gets this version, and the commands of docs/runbooks/upgrade.md are typed as they stand there. The version of
M3 has neither copies nor a pause, so the first two of them have to wait for the next upgrade.

The helpers of the tests look for the passwords of a lab in their own folder. So this runs from a third
folder, which has this version all the time, and which shares lab/ with the folder that is upgraded.
"""
import atexit
import json
import os
import shutil
import signal
import subprocess
import sys
import time

import labs
from bench import SMALL, Mark, Probe, candidate, figures, forge, good, image, journal, lab, objects, says, signing, spec, teams
from lib import ROOT, check, evidence, kubectl, main, run, until
from shell import steps

M3 = "6f31fcb"                                                       # the version before
NAME = os.environ.get("UPGRADE", "")                                 # set for the run in the third folder
AUTO = {"mode": "auto", "minReplicas": 2, "maxReplicas": 5, "targetCPUUtilization": 65}
KEPT = {"operations": "id", "operation_events": "number", "applications": "lifecycle_id", "tenants": "id", "principals": "id", "memberships": "(tenant_id, principal_id, role)", "forge_accounts": "forge_user_id"}
mark = Mark()


def outside():
    """Makes the folders and the room for the second lab, and brings the first one back at the end."""
    number = time.strftime("%m%d%H%M%S", time.gmtime())
    work, commit = ROOT / "lab" / "m5" / "upgrade" / number, run("git", "rev-parse", "HEAD")
    for folder, version in (("sanad", M3), ("tests", commit)):
        run("git", "clone", "-q", "--no-checkout", ROOT, work / folder)
        run("git", "-C", work / folder, "checkout", "-q", "--detach", version)
    (work / "sanad" / "lab" / "secrets").mkdir(parents=True, mode=0o700)
    run("cp", "-a", ROOT / "lab" / "secrets" / "cosign", work / "sanad" / "lab" / "secrets")          # the key of the service that builds images
    (work / "tests" / "lab").symlink_to(work / "sanad" / "lab")
    labs.aside()
    try:
        inside = subprocess.Popen([sys.executable, "-B", work / "tests" / "tests" / "m5" / "m5_04_upgrade.py"], env={**os.environ, "UPGRADE": f"sanad-m504-{number}", "EVIDENCE_DIR": str(evidence("x").parent)})
        signal.signal(signal.SIGTERM, lambda *_: inside.terminate())
        return inside.wait()
    finally:
        labs.back()
        shutil.rmtree(work, ignore_errors=True)


def facts():
    """What an upgrade may not change."""
    apps = {f"{a['metadata']['namespace']}/{a['metadata']['name']}": a for a in objects("applications.sanad.internal", "-A")}
    listed = lambda name, space: json.loads(kubectl("get", "configmap", name, "-n", space, "-o", "json")).get("data") or {}
    registers = {"image-decisions": listed("image-decisions", "platform-system"), "app-lifecycles": {space: listed("app-lifecycles", space) for space in labs.TENANTS}}
    return {"journal": {table: {k: json.loads(v) for k, v in journal(f"SELECT {key}::text, to_jsonb(t)::text FROM platform.{table} t")} for table, key in KEPT.items()},
            "apps": {name: [a["metadata"]["uid"], a["metadata"]["generation"], a["spec"]] for name, a in apps.items()}, "registers": registers}


def pods():
    """Every Pod of the apps, with the starts of its containers."""
    return {f"{p['metadata']['namespace']}/{p['metadata']['name']}": [p["metadata"]["uid"], [c["restartCount"] for c in p["status"].get("containerStatuses", [])]]
            for p in objects("pods", "-A", "-l", "sanad.internal/app") if p["metadata"]["namespace"] in labs.TENANTS}


def put_back():
    old.stop()
    for log in (old.folder / "lab" / "platform").glob("*.log"):
        shutil.copy(log, evidence(log.name))
    for what in ("monitoring-stop", "services-down", "down"):
        old.make(what, ok=False)


old = labs.Lab((ROOT / "lab").resolve().parent, COMPOSE_PROJECT_NAME=NAME)


@check("a second lab runs the version of M3")
def _():
    global alpha, beta
    assert old.commit().startswith(M3), old.commit()
    old.make("lab")
    old.make("services", "controller")
    old.start()
    for name in labs.TENANTS:
        old.make("tenant", FILE=f"deploy/local/{name}.yaml")
    forge.accounts("dana", "mona", "omar", "rita", "lina")
    alpha, beta = teams()
    [(migration,)] = journal("SELECT max(version) FROM platform.migrations")
    return f"commit {M3}, whose journal has {migration} migrations"


@check("both teams work with it: running apps, a removed one, and requests that ended, that wait and that have just merged")
def _():
    global clients, waiting, late, ended
    run("make", "-s", "fixture")
    a, b, client = signing.publish("localhost:5001/approved/fixture:a"), signing.publish("localhost:5001/approved/fixture:b"), image("probe", "probe", "tests/m5/probe/main.go")
    alpha.release("web", spec(a, 3))
    alpha.release("web", spec(b, 3, FIXTURE_STEP="two"))
    beta.release("shop", {**spec(a, 2), "scaling": AUTO})
    alpha.release("gone", spec(a, 1, SMALL))
    removed = alpha.accepted(alpha.path("gone", "decommission"), {"baseRelease": alpha.app("gone")["desiredRelease"], "confirmName": "gone"}, alpha.remover)
    alpha.approve(removed)
    clients = {}
    for team, app in ((alpha, "web"), (beta, "shop")):
        team.release("carrier", spec(client, 1, SMALL))
        clients[app] = Probe(team.name, client, label=f"asked-{app}", service=f"1,5s,http://{app}/")
    withdrawn = beta.request("shop", {**spec(b, 2), "scaling": AUTO})
    beta.close(withdrawn)
    until(lambda: alpha.operation(removed)["final"] and beta.operation(withdrawn)["final"], "both to end", 300, 0.5)
    ended = {o: t.operation(o)["state"] for t, o in ((alpha, removed), (beta, withdrawn))}
    waiting = beta.request("shop", {**spec(b, 2, FIXTURE_STEP="after"), "scaling": AUTO})
    beta.reach(waiting, "AwaitingApproval")
    late = alpha.request("late", spec(a, 2))
    alpha.approve(late)
    until(lambda: alpha.operation(late)["mergeCommit"], "the merge", 60, 0.1)
    return f"one ended as {', one as '.join(ended.values())}, {waiting} waits, and {late} has merged"


@check("the runbook brings the new version into force, and nobody can send a request for less than ten minutes")
def _():
    global before, running, newest, commit
    had = objects("pods", "-n", "platform-system", "-l", "app=application-controller")
    typed = steps("upgrade")
    assert [c.split()[0:2] for c in typed[:2]] == [["make", "backup"], ["sanad", "admin"]], typed[:2]
    said = old.make("backup", ok=False)
    assert "No rule to make target" in said, said
    assert "backup" not in (old.folder / "Makefile").read_text() and "admin" not in old.type("lab/bin/sanad", "help", ok=False)
    mark("the last request before")
    old.stop()
    before, running = facts(), pods()
    commit = run("git", "rev-parse", "HEAD")
    old.type("git", "fetch", "-q", ROOT, commit)
    old.type("git", "checkout", "-q", "--detach", commit)
    old.names = {"LAB": NAME}                                       # `make services` writes it down, for every later command
    for command in typed[2:]:
        if command == "make platform":
            old.start()
            newest = alpha.accepted(alpha.path("web", "changes"), {"baseRelease": alpha.app("web")["desiredRelease"], "spec": {**alpha.app("web")["spec"], "config": {"nonSecret": {"FIXTURE_STEP": "new"}, "secretRefs": []}}})
            mark("the first request after")
        elif command.startswith("sanad admin open"):
            old.make("administrators", NAMES="vera")                # there was no administrator before
            lab.build("sanad")
            vera = lab.Terminal("vera", ROOT / "lab" / "m5", "team-alpha")
            vera.login()
            assert vera.sanad("admin", "status")["mode"] == "open", "nobody had paused it"
        else:
            old.type("bash", "-ec", command)
    now = objects("pods", "-n", "platform-system", "-l", "app=application-controller")
    assert not {p["metadata"]["uid"] for p in had} & {p["metadata"]["uid"] for p in now if not p["metadata"].get("deletionTimestamp")}, "the old controller is still there"
    [(migration,)] = journal("SELECT max(version) FROM platform.migrations")
    return f"{candidate()}. The journal has {migration} migrations now, and the pause took {mark.span('upgrade: no new requests'):.0f} s"


@check("no Pod of an app was replaced or started again, and every ID and state is kept")
def _():
    same, left = pods(), {name for name in running if "/late-" not in name and "/gone-" not in name}
    assert left and all(same.get(name) == running[name] for name in left), {name: (running[name], same.get(name)) for name in left if same.get(name) != running[name]}
    after = facts()
    evidence("facts.json").write_text(json.dumps({"before": before, "after": after}, indent=1) + "\n")
    # New columns may come. What is still open goes on, so only its request has to be the same.
    asked = ("id", "release_id", "tenant_id", "app_name", "lifecycle_id", "type", "requested_by", "recovery_epoch", "idempotency_key", "intent_hash", "spec", "spec_fingerprint", "base_release", "created_at", "proposal_number", "proposal_head")
    for table, rows in before["journal"].items():
        for key, row in rows.items():
            fields = asked if table == "operations" and not row["closed_at"] else row
            changed = {f: (row[f], after["journal"][table].get(key, {}).get(f)) for f in fields if row[f] != after["journal"][table].get(key, {}).get(f)}
            if table == "applications" and row["name"] == "late":
                changed.pop("verified_release", None)               # its rollout has ended meanwhile
            assert not changed, f"{table} {key}: {changed}"
    assert before["registers"]["app-lifecycles"] == after["registers"]["app-lifecycles"], "the register of the lifecycles has changed"
    assert before["registers"]["image-decisions"].items() <= after["registers"]["image-decisions"].items(), "an approved image is missing"
    for name, (uid, generation, wanted) in before["apps"].items():
        assert name in after["apps"] and after["apps"][name] == [uid, generation, wanted], f"{name} was changed"
    return f"{len(left)} Pods, {len(before['journal']['operations'])} operations with {len(before['journal']['operation_events'])} events, {len(before['apps'])} apps in the cluster"


@check("what had merged becomes Ready, what waited can be approved, and a new change goes the whole way")
def _():
    alpha.reach(late, "Ready", timeout=300)
    beta.approve(waiting)
    beta.reach(waiting, "Ready", timeout=300)
    alpha.approve(newest)
    alpha.reach(newest, "Ready", timeout=300)
    assert says(alpha.name, "web")["config"]["FIXTURE_STEP"] == "new" and says(beta.name, "shop")["config"]["FIXTURE_STEP"] == "after"
    assert ended == {o: t.operation(o)["state"] for t in (alpha, beta) for o in ended if t.developer.call("GET", f"/v1/operations/{o}")[0] == 200}
    return f"{late}, {waiting} and {newest}"


@check("both apps answered every second, during the upgrade and after it")
def _():
    out = {}
    for app, client in clients.items():
        client.stop()
        found = client.answers()
        bad = [a for a in found if not good(a)]
        out[app] = figures.gaps([(a.due, a.done, good(a)) for a in found])
        assert len(found) > 100 and not bad, f"{app}: {bad[:3]}"
    evidence("answers.json").write_text(json.dumps(out, indent=1) + "\n")
    return "; ".join(f"{app}: {o['requests']} requests, the longest time without an answer was {o['longest_without']:.1f} s" for app, o in out.items())


@check("no output holds a password, and the second lab is gone")
def _():
    put_back()
    text = "".join(file.read_text(errors="ignore") for file in lab.lib.EVIDENCE.iterdir() if file.is_file())
    hidden = [forge.key(name.name) for name in forge.KEYS.iterdir()] + [forge.secret(name) for name in ("forge-admin", "database", "cosign/password")]
    assert not [1 for one in hidden if one in text], "a secret is in the output"
    left = [name for name in run("docker", "ps", "-a", "--format", "{{.Names}}").split() if name.startswith("sanad-")]
    assert not left and not run("docker", "volume", "ls", "-q", "--filter", f"name={NAME}"), left


if __name__ == "__main__":
    if not NAME:
        sys.exit(outside())
    atexit.register(put_back)
    main()
