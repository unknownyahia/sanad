#!/usr/bin/env python3
"""Package 5.3: everything is lost, and the platform comes back in a new lab, with its time.

    tests/m5/m5_03_restore.py       # needs `make platform` with a recovery store on another computer, about 40 minutes

The lab gets a request that waits and a release from the last minute. Then its platform is killed, and
its cluster and services make room. Their data stays on this computer, but the new lab cannot see it: it
has another folder and another name. It gets only what docs/runbooks/restore.md allows: the project,
lab/secrets from a copy, and the recovery store. Then this types the commands of the runbook.

Two things differ from a real loss. A recovery begins a new epoch, so the new lab works on a copy of the
ledger, the mirrors and the images. On the recovery store itself, this only reads. And this computer still
has the programs of setup.sh and the images of the services, so nobody downloads them again.

Keycloak's data is copied, because Keycloak stands in for a service of the company that has not failed.
"""
import atexit
import datetime
import json
import re
import shutil
import time

import labs
from bench import Mark, candidate, forge, journal, lab, now, says, teams
from lib import ROOT, check, evidence, main, run, secret, until

SOURCE = (ROOT / "lab" / "platform" / "store").read_text().strip()
NAME, WORK = f"sanad-m503-{forge.RUN}", ROOT / "lab" / "m5" / "restore" / forge.RUN
# What a merge has left in the journal. After a recovery, no field may differ.
MERGED = """SELECT id::text, tenant_id::text, app_name, lifecycle_id, type, requested_by::text, recovery_epoch, idempotency_key::text, intent_hash, spec, spec_fingerprint,
            base_release, proposal_head, reviewer::text, policy_version, created_at, merge_commit FROM platform.operations WHERE merge_commit IS NOT NULL"""
APPS = """SELECT t.name || '/' || a.name || ' ' || a.lifecycle_id, a.lifecycle_state, a.approved_release
          FROM platform.applications a JOIN platform.tenants t ON t.id = a.tenant_id"""
# What nobody may change once it is there, with the key of each table.
KEPT = {"operation_events": "number", "tenants": "id", "principals": "id", "memberships": "(tenant_id, principal_id, role)", "forge_accounts": "forge_user_id", "operator_events": "number"}
mark, returned, new = Mark(), True, labs.Lab(WORK / "sanad", LAB=NAME)


def lines(table):
    return dict(journal(f"SELECT {KEPT[table]}::text, to_jsonb(t)::text FROM platform.{table} t"))


def state():
    """What must not change: every merge, every app with its lifecycle and its release, and main of every tenant."""
    mains = {name: forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{repository}/branches/main", password=secret("forge-admin"))).json["commit"]["id"]
             for name, repository in journal("SELECT name, repository FROM platform.tenants")}
    return {"merges": {row[0]: row for row in journal(MERGED)}, "apps": {row[0]: row[1:] for row in journal(APPS)}, "mains": mains}


def differ(one, two):
    return {part: {k: (one[part].get(k), two[part].get(k)) for k in {*one[part], *two[part]} if one[part].get(k) != two[part].get(k)} for part in one if one[part] != two[part]}


def changed(team, app, value):
    return {**team.app(app)["spec"], "config": {"nonSecret": {"FIXTURE_RESTORE": value}, "secretRefs": []}}


def in_store():
    """Until when the recovery store has the journal for sure. The process that sends it there says when it had
    nothing more to send, and the newest entries can be in a file that the database finishes up to a minute later."""
    text = run("curl", "-sf", "http://127.0.0.1:9185/metrics")
    return float(re.search(r'^sanad_backup_log_until_timestamp_seconds\{place="store"\} (\S+)$', text, re.M)[1]) - 60


def put_back():
    """Removes the new lab and brings the first one back. This happens after a failure as well, and once."""
    global returned
    if returned:
        return
    returned = True
    if new.process:
        new.stop()
        for log in (new.folder / "lab" / "platform").glob("*.log"):
            shutil.copy(log, evidence(f"new-{log.name}"))
    if new.folder.exists():
        for what in ("monitoring-stop", "services-down", "down"):
            new.make(what, ok=False)
    run("docker", "volume", "rm", f"{NAME}_keycloak", ok=False)
    shutil.rmtree(WORK, ignore_errors=True)                         # it holds a copy of lab/secrets
    labs.back()


atexit.register(put_back)


@check("before the loss, one request waits for its approval, and one release is some seconds old")
def _():
    global alpha, beta, waiting, ran
    ran = candidate()
    alpha, beta = teams()
    labs.ready(("team-alpha", "web"), ("team-beta", "shop"))
    (WORK / "own").mkdir(parents=True, mode=0o700)
    run("cp", "-a", (ROOT / "lab" / "secrets").resolve(), WORK / "own" / "secrets")      # it can be a link, and the new lab writes into its own
    waiting = beta.request("shop", changed(beta, "shop", forge.RUN))
    beta.reach(waiting, "AwaitingApproval")
    asked = now().timestamp()
    # The journal goes to the store once a minute. The store shall know this request, and not yet the release.
    until(lambda: in_store() > asked, "the recovery store to have the request", 300, 1)
    released = alpha.release("web", changed(alpha, "web", forge.RUN))
    return f"{ran}. The request {waiting} waits, and {released} is Ready"


@check("the platform, its services and its cluster are gone")
def _():
    global returned, lost, before, had, old
    returned = False
    lost = mark("the loss", labs.kill())
    before, had, old = state(), {table: lines(table) for table in KEPT}, labs.cluster()
    first = labs.home()
    first.make("monitoring-stop")
    image = run("docker", "inspect", "sanad-database", "--format", "{{.Config.Image}}")
    run("docker", "stop", "sanad-keycloak")
    run("docker", "volume", "create", "--label", f"com.docker.compose.project={NAME}", "--label", "com.docker.compose.volume=keycloak", f"{NAME}_keycloak")
    run("docker", "run", "--rm", "--memory", "256m", "--user", "0", "--entrypoint", "cp", "--volume", "sanad_keycloak:/from:ro", "--volume", f"{NAME}_keycloak:/to", image, "-a", "/from/.", "/to/")
    first.make("services-stop")
    first.make("down")
    left = [name for name in run("docker", "ps", "-a", "--format", "{{.Names}}").split() if name.startswith("sanad-")]
    assert not left, left
    return f"at {lost:%H:%M:%S} UTC, with {len(before['merges'])} merges, {len(before['apps'])} apps and {len(had['operation_events'])} events in the journal"


@check("a new folder, a new cluster, and new volumes that are filled from the recovery store")
def _():
    global counted
    mark("the restore begins")
    run("git", "clone", "-q", "--no-checkout", ROOT, new.folder)
    new.type("git", "checkout", "-q", "--detach", run("git", "rev-parse", "HEAD"))
    (new.folder / "lab").mkdir()
    run("cp", "-a", WORK / "own" / "secrets", new.folder / "lab" / "secrets")
    new.make("lab")
    mark("the new cluster is there")
    assert labs.cluster() != old, "this is the old cluster"
    said = new.make("restore", RECOVERY_STORE=SOURCE)
    mark("the new volumes are full")
    new.make("services", "controller")
    until(lambda: journal("SELECT pg_is_in_recovery()") == [(False,)], "the database to accept writes", 600, 0.5)
    mark("the services run")
    assert journal("SELECT write_mode FROM platform.platform_state") == [("recovery",)], "the journal does not know that it came from a copy"
    # The copy may lack the last minute. Only one line may be new: the journal itself has noticed that it came from a copy.
    there = {table: lines(table) for table in KEPT}
    strange = {(table, *row) for table in KEPT for row in there[table].items() - had[table].items()}
    noticed = {row for row in strange if row[0] == "operator_events" and (json.loads(row[2])["after"] or {}).get("mode_reason") == "the journal came back from a copy"}
    assert len(noticed) == 1 and strange == noticed, sorted(strange)[:5]
    del there["operator_events"][noticed.pop()[1]]
    counted = {table: [len(there[table]), len(had[table])] for table in KEPT}
    evidence("copied.json").write_text(json.dumps({table: {"in the copy": one, "lost with the lab": two} for table, (one, two) in counted.items()}, indent=1) + "\n")
    copies = [line.split(", in ")[0] for line in said.splitlines() if line.startswith("restored ")]
    return f"{'; '.join(copies)}. {counted['operation_events'][0]} of {counted['operation_events'][1]} events are there"


@check("make recover puts the stores in order. No merge is missing, and every app has its release")
def _():
    store = WORK / "store"
    (store / "mirrors").mkdir(parents=True)
    for name in ("ledger.git", *(f"mirrors/{t}.git" for t in before["mains"])):
        run("git", "clone", "-q", "--mirror", f"{SOURCE}/{name}", store / name)
    run("scp", "-q", "-r", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", f"{SOURCE}/images", store, timeout=1800)
    mark("the ledger, the mirrors and the images are copied")
    assert "Nothing was changed" in new.make("recover", RECOVERY_STORE=store)
    report = new.make("recover", RECOVERY_STORE=store, REASON="the laptop with the whole lab was lost", INCIDENT=f"{lost:%Y-%m-%dT%H:%M:%SZ}")
    evidence("report.txt").write_text(report)
    mark("the stores are in order")
    point = re.search(r"Until (\S+ \S+) UTC, nothing is missing in any store", report)
    assert point, report
    mark("the recovery point", datetime.datetime.strptime(point[1], "%Y-%m-%d %H:%M:%S").replace(tzinfo=datetime.timezone.utc), told=True)
    assert state() == before, differ(state(), before)
    return f"all {len(before['merges'])} merges are equal in every field, and {mark.span('restore: work that could be lost') / 60:.1f} minutes lie between the recovery point and the loss"


def patiently(what, **names):
    """The store of the exercise is new. So the first daily copies are due at once, and the forge stands still for
    them. The runbook says to repeat a command then. A copy that takes longer than ten minutes is given up."""
    end = time.monotonic() + 720
    while True:
        try:
            return new.make(what, **names)              # it waits up to a minute itself
        except AssertionError as e:
            if "the forge does not answer" not in str(e) or time.monotonic() > end:
                raise


@check("the platform runs, both tenants are there, and an administrator opens it")
def _():
    new.start(RECOVERY_STORE=WORK / "store")
    for name in labs.TENANTS:
        patiently("tenant", FILE=f"deploy/local/{name}.yaml")
    new.make("administrators", NAMES="vera")
    lab.build("sanad")
    vera = lab.Terminal("vera", WORK, "team-alpha")
    vera.login()
    status = vera.sanad("admin", "status")
    assert status["mode"] == "restricted", status
    until(lambda: vera.sanad("admin", "open", "--comment", "The report is read"), "the platform to open", 300, 2)      # it first settles what had begun
    mark("the platform is open")
    return f"the command said before: {status}"[:300]


@check("a new change gets from the request to Ready in the new lab, and the clock stops")
def _():
    newest = alpha.request("web", changed(alpha, "web", f"{forge.RUN}-after"))
    alpha.approve(newest)
    alpha.reach(newest, "Ready", timeout=1800)
    mark("the new change is Ready")
    assert says("team-alpha", "web")["config"]["FIXTURE_RESTORE"] == f"{forge.RUN}-after"
    return f"{mark.span('restore: until a new change is Ready') / 60:.1f} minutes after the restore began"


@check("every other app runs with its release, and the request that waited goes on")
def _():
    now_there, was = state()["apps"], before["apps"]
    others = {app for app in was if not app.startswith("team-alpha/web ")}
    assert now_there.keys() == was.keys() and all(now_there[app] == was[app] for app in others), differ({"apps": now_there}, {"apps": was})
    active = [app.split(" ")[0].split("/") for app, (state_, _) in was.items() if state_ == "active"]
    until(lambda: labs.ready(*((tenant, app) for tenant, app in active)), "every app to be Ready", 300, 2)
    beta.approve(waiting)
    beta.reach(waiting, "Ready", timeout=300)
    assert says("team-beta", "shop")["config"]["FIXTURE_RESTORE"] == forge.RUN
    return f"{len(active)} apps are Ready, and {len(was) - len(active)} that were removed stay removed. The request {waiting} has kept its number"


@check("the new lab makes copies and watches itself")
def _():
    new.make("backup", RECOVERY_STORE=WORK / "store")
    new.make("monitoring")
    return "; ".join(f"{what}: {seconds:.0f} s" for what, seconds in new.typed if what.startswith("make") and "=" not in what)


@check("the new lab is gone, the first one is as it was, and no output holds a password")
def _():
    put_back()
    assert not WORK.exists(), "the copy of lab/secrets is still there"
    assert state() == before, differ(state(), before)
    beta.close(waiting, "It was approved in the other lab only")
    text = "".join(file.read_text(errors="ignore") for file in lab.lib.EVIDENCE.iterdir() if file.is_file())
    hidden = [forge.key(name.name) for name in forge.KEYS.iterdir()] + [secret(name) for name in ("forge-admin", "database", "cosign/password")]
    assert not [1 for one in hidden if one in text], "a secret is in the output"
    return f"{len(before['merges'])} merges, and both apps are Ready"


if __name__ == "__main__":
    main()
