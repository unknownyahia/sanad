#!/usr/bin/env python3
"""Package 4.5: the way back after a loss, with `make recover` as docs/runbooks/restore.md describes it.

    tests/m4/m4_05_recover.py        # needs `make lab`, `make services` and `make controller`, about 15 minutes

This run has a platform, a journal and a recovery store of its own, and loses them one after the
other. First the journal goes back to an older copy. Then the forge loses a repository, a merge and
an account. At the end, the recovery store loses the ledger. m4_05_restore.py shows how the real
copies of the lab's journal and forge come back.
"""
import atexit
import datetime
import json
import os
import re
import shutil
import signal
import time
import uuid

import psycopg

from shell import Window, follow, lab, lib, somebody, steps          # first: it makes the other helpers importable
import images
from common import Requests
from images import Image
from lab import cut_everywhere, forge, journals, people
from lib import check, evidence, run, until

# What a merge record and Git know about an operation.
FIELDS = """id::text, tenant_id::text, app_name, lifecycle_id, type, requested_by::text, recovery_epoch, idempotency_key::text, intent_hash, spec, spec_fingerprint,
            base_release, proposal_head, reviewer::text, policy_version, created_at, merge_commit"""


# --- helpers -----------------------------------------------------------------------------
def stop():
    for process in (platform.merge_service, platform.git_worker, platform.observer, platform.api):
        process.stop()


def start():
    platform.api.start()
    until(lambda: lab.call("GET", "/readyz")[0] == 200, "the API to be ready", 30, 0.1)
    for process in (platform.git_worker, platform.merge_service, platform.observer):
        process.start()


def database(name):
    return psycopg.connect(journals.Journal.address(name), autocommit=True)


def copy(source, target):
    """Puts a copy of a database into the place of another one. Nobody may use either of them meanwhile."""
    for link in platform.journal.local.__dict__.pop("links", {}).values():
        link.close()
    with database("postgres") as db:
        db.execute(f'DROP DATABASE IF EXISTS "{target}" WITH (FORCE)')
        db.execute(f'CREATE DATABASE "{target}" TEMPLATE "{source or "template1"}"')


def merged(name):
    with database(name) as db:
        return {row[0]: row for row in db.execute(f"SELECT {FIELDS} FROM platform.operations WHERE merge_commit IS NOT NULL").fetchall()}


def settings():
    return dict(zip(("epoch", "commit", "mode", "reason"), platform.operator("SELECT recovery_epoch, ledger_commit, write_mode, mode_reason FROM platform.platform_state")[0]))


def known_as(name):
    """The journal's ID of somebody. It keeps the name that it heard first, at a sign-in or in the file of a tenant."""
    return platform.journal.one("operator", "SELECT id::text FROM platform.principals WHERE name = ANY (%s)", [name, f"{name.capitalize()} Lab"])


def heads(folder):
    return run("git", "-C", folder, "for-each-ref", "--format=%(refname) %(objectname)")


def everything():
    """What somebody who only looks must not change: the journal, the recovery store, the repositories and the cluster."""
    store = platform.journal.store
    return {"operations": platform.operator("SELECT id::text, state, version FROM platform.operations ORDER BY id"), "settings": settings(),
            "store": [heads(store / "ledger.git"), *(heads(store / "mirrors" / f"{t.name}.git") for t in (alpha, beta))],
            "main": [t.forge.main() for t in (alpha, beta)],
            "proposals": [(t.name, p["number"], p["state"], p["head"]["sha"]) for t in (alpha, beta) for p in t.forge.proposals()],
            "cluster": [(a["metadata"]["namespace"], a["metadata"]["name"], a["metadata"]["generation"]) for t in (alpha, beta) for a in lib.objects("applications.sanad.internal", "-n", t.name)]}


def release(tenant, app):
    return json.loads(lib.kubectl("get", "applications.sanad.internal", app, "-n", tenant.name, "-o", "json"))["spec"]["release"]["id"]


def lines(said, word):
    return [line.removeprefix(word + ": ") for line in said.splitlines() if line.startswith(word + ": ")]


def one(said, word, *parts):
    """The one line that begins with a word and holds all parts."""
    found = [line for line in lines(said, word) if all(part in line for part in parts)]
    assert len(found) == 1, f"{len(found)} lines with {word}: and {parts} in {said}"
    return found[0]


def recover(why, code=0, **more):
    """The second step of the runbook, with this reason and the present time."""
    now = datetime.datetime.now(datetime.timezone.utc)
    return follow(steps("restore")[1], vera, code, timeout=300, **{"the disk with the database failed": why, "2026-12-24T09:00:00Z": f"{now:%Y-%m-%dT%H:%M:%SZ}"}, **more)


def line_said():
    """What the interrupted recovery had said until then."""
    return Interrupted.window.read()


class Interrupted:
    """The same as something that the proxies can kill. It reaches the database through one of them."""

    def start(self):
        kept = vera.shell["JOURNAL"]
        vera.shell["JOURNAL"] = kept.replace(journals.ADDRESS, line.address("database"))
        Interrupted.window = Window(steps("restore")[1], vera, **{"2026-12-24T09:00:00Z": f"{lost_at:%Y-%m-%dT%H:%M:%SZ}"})
        vera.shell["JOURNAL"] = kept
        self.process = self.window.process
        return self

    def stop(self, kill=True):
        os.killpg(self.process.pid, signal.SIGKILL)
        return self.process.wait(10)


def dies_after(tenant, operation):
    """Approves a proposal, and kills the merge service between the merge and its record."""
    platform.merge_service.stop()
    line.start(platform.merge_service, (f"to the store: push to /mirrors/{tenant.name}.git", 1), "kill", tenants=tenant.name)
    tenant.approve(operation)
    until(line.acted.is_set, "the merge", 60, 0.05)
    line.disarm()
    tenant.forge.fetch()
    main = tenant.forge.main()
    assert operation in tenant.forge.local.git("log", "-1", "--format=%B", main + "^2"), "another commit was merged"
    assert main not in heads(platform.journal.store / "mirrors" / f"{tenant.name}.git"), "the mirror has it already"
    return main


def opens():
    """The runbook says to look and to open. After a change of main, the merge service needs a moment."""
    def tries():
        window = Window(steps("restore")[3], vera)
        until(lambda: window.process.poll() is not None, "sanad", 30, 0.1)
        return window.process.returncode == 0
    until(tries, "the platform to open", 30, 1)


# --- the journal -------------------------------------------------------------------------
@check("a copy of the journal is made, and the platform goes on working. Two merges get no record")
def _():
    global platform, alpha, beta, alpha_setup, beta_setup, line, vera, image, asks, OLD, TRUTH
    global request, first, second, known, new, gone, away, again, slow, later, lost, lost_number, lost_request, proved, unproved, mains
    lab.build("sanad", "tenant-setup", "emergency", "platform-recover", "platform-setup")
    people.create("vera", people.administrator())
    platform = lab.Platform("m4_05")
    platform.data.mkdir(parents=True, exist_ok=True)
    OLD, TRUTH = f"{platform.journal.name}_old", f"{platform.journal.name}_truth"
    line = cut_everywhere(platform.journal)
    store = f"git://{line.address('store')}"
    platform.start(ledger=f"{store}/ledger.git", mirrors=f"{store}/mirrors")
    (alpha_setup, alpha), (beta_setup, beta) = platform.onboard("re-alpha"), platform.onboard("re-beta")
    vera = somebody(platform, "vera", alpha)
    vera.login()
    follow('make administrators NAMES="vera"', vera)
    image = {name: Image(name, like=like) for name, like in (("web", "a"), ("web-2", "b"), ("new", "a"))}

    begun = [(t, t.create(app, image["web"])) for t, app in ((alpha, "web"), (alpha, "old"), (alpha, "late"), (beta, "api"), (beta, "pay"))]
    for tenant, operation in begun:
        tenant.approve(operation)
    for tenant, operation in begun:
        tenant.reach(operation, "Ready")
    asks = Requests(alpha, "web")
    known, proved, slow = alpha.change("late", image["web-2"]), beta.change("api", image["web-2"]), beta.change("pay", image["web-2"])
    alpha.reach(known, "AwaitingApproval"), beta.reach(proved, "AwaitingApproval")
    beta.approve(slow)
    until(lambda: beta.operation(slow)["state"] in ("Approved", "Syncing", "Progressing"), "the merge", 60, 0.05)
    stop()
    assert platform.journal.state(slow)["state"] in ("Approved", "Syncing", "Progressing"), "this one shall be on its way in the copy"
    copy(platform.journal.name, OLD)
    for name in (OLD, TRUTH):
        atexit.register(lambda name=name: database("postgres").execute(f'DROP DATABASE IF EXISTS "{name}" WITH (FORCE)'))
    with database(OLD) as db:                                       # a server that was restored from a copy goes on in a new timeline
        db.execute("UPDATE platform.platform_state SET timeline = timeline - 1")
    start()

    # From here on, nothing is in the copy. First two changes of one app, and one of them through a client that will ask again.
    beta.reach(slow, "Ready")
    request = (alpha.path("web", "changes"), {"baseRelease": alpha.app("web")["desiredRelease"], "spec": lab.wanted(image["web-2"])}, lab.uuid7())
    status, answer = alpha.developer.request(*request)
    assert status == 202, answer
    first, new, gone, later = answer["id"], alpha.create("new", image["new"]), alpha.decommission("old"), beta.change("pay", image["web"], ROUND=2)
    alpha.approve(first, known, new, gone), beta.approve(later)
    alpha.reach(first, "Ready"), alpha.reach(known, "Ready"), alpha.reach(new, "Ready"), alpha.reach(gone, "Deleted"), beta.reach(later, "Ready")
    second = alpha.change("web", image["web"], ROUND=2)
    away = alpha.accepted(alpha.path("old", "archive"), {"baseRelease": alpha.app("old")["desiredRelease"], "confirmName": "old"}, alpha.remover)
    alpha.approve(second, away)
    alpha.reach(second, "Ready"), alpha.reach(away, "Archived")
    again = alpha.create("old", image["web"])                       # the name goes to a new app
    alpha.approve(again)
    alpha.reach(again, "Ready")
    lost_request = (alpha.path("web", "changes"), {"baseRelease": f"rel-{second}", "spec": lab.wanted(image["web-2"], ROUND=3)}, lab.uuid7())
    status, answer = alpha.developer.request(*lost_request)
    assert status == 202, answer
    lost = answer["id"]
    alpha.reach(lost, "AwaitingApproval")                           # nobody approves it
    lost_number = platform.journal.state(lost)["number"]

    # The journal's copy knows the first of these requests, and does not know the second. Argo CD brings both to the cluster.
    mains = {beta.name: dies_after(beta, proved)}
    unproved = alpha.change("late", image["web"], ROUND=9)
    alpha.reach(unproved, "AwaitingApproval")
    mains[alpha.name] = dies_after(alpha, unproved)
    until(lambda: (release(beta, "api"), release(alpha, "late")) == (f"rel-{proved}", f"rel-{unproved}"), "both merges in the cluster", 90)
    return f"the copy has {len(merged(OLD))} merges, and the journal {len(merged(platform.journal.name))}"


@check("a journal that came back from a copy can be read, and nothing can be written, whatever runs on it")
def _():
    global lost_at, went
    stop()
    copy(platform.journal.name, TRUTH)
    copy(OLD, platform.journal.name)
    image["new"].lose(whole=True, signed=True)                      # the registry has lost something as well
    unsigned = run("cosign", "verify", "--key", lib.ROOT / "lab" / "secrets" / "cosign" / "release.pub", "--rekor-threshold=0", image["new"].reference, ok=False)
    assert unsigned.returncode, "the registry still has the signature"
    lost_at, went = datetime.datetime.now(datetime.timezone.utc), time.monotonic()
    start()
    assert (settings()["mode"], settings()["reason"]) == ("recovery", "the journal came back from a copy"), settings()
    before = everything()
    status, answer = alpha.developer.call("GET", "/v1/platform")
    assert (status, answer["writeMode"]) == (200, "recovery"), answer
    for path, body, key in (request, lost_request):                 # the client had no answer, and asks again
        status, answer = alpha.developer.request(path, body, key)
        assert (status, answer["code"]) == (503, "restricted_mode"), answer
    closed = vera.sanad("admin", "open", "--comment", "x", ends=6)
    assert closed["code"] == "write_mode_conflict" and "recover" in closed["detail"], closed
    time.sleep(20)
    after = everything()
    assert after == before, {k: (before[k], after[k]) for k in before if before[k] != after[k]}


@check("make recover first says what it would do, and changes nothing")
def _():
    before = everything()
    said = follow(steps("restore")[0], vera, timeout=300)
    after = everything()
    assert after == before, {k: (before[k], after[k]) for k in before if before[k] != after[k]}
    assert "Nothing was changed" in said and not lines(said, "done"), said
    planned.extend(lines(said, "would do"))
    return f"{len(planned)} steps, {len(lines(said, 'lost'))} losses"


planned = []


@check("the journal gets back every merge that somebody can prove, equal in every field, also after an interruption")
def _():
    global report
    epoch = settings()["epoch"]
    line.start(Interrupted(), ("to the database: run restore_operation", 3), "kill")
    until(line.acted.is_set, "the third operation to come back", 120, 0.05)
    line.disarm()
    assert settings()["mode"] == "recovery" and settings()["epoch"].startswith("2-"), settings()
    half = len(merged(platform.journal.name))
    said = follow(steps("restore")[1], vera, timeout=300, **{"2026-12-24T09:00:00Z": f"{lost_at:%Y-%m-%dT%H:%M:%SZ}"})
    assert f"the recovery that began in the epoch {settings()['epoch']} goes on" in said, said

    truth, now = merged(TRUTH), merged(platform.journal.name)
    assert {proved, unproved} <= set(truth) and not {proved, unproved} & set(merged(OLD)) and len(merged(OLD)) < half < len(truth) - 1, (half, len(truth))
    assert set(now) == set(truth) - {unproved}, set(now) ^ set(truth)
    wrong = {i: (truth[i], now[i]) for i in now if now[i] != truth[i]}
    assert not wrong, wrong
    assert now[proved][-1] == mains[beta.name] and now[proved][-4] == known_as("mona"), now[proved]
    order = "SELECT operation_id::text FROM platform.operation_events WHERE to_state = 'Approved' ORDER BY number"
    with database(TRUTH) as then, database(platform.journal.name) as db:
        for tenant in (alpha, beta):
            mine = [[i for i, in one.execute(order).fetchall() if now.get(i, ("", ""))[1] == tenant.id] for one in (then, db)]
            assert mine[0] == mine[1], f"the merges came back in another order: {mine}"
        apps = "SELECT tenant_id::text, lifecycle_id, name, lifecycle_state, approved_release FROM platform.applications WHERE approved_release IS NOT NULL ORDER BY 1, 2"
        other = [(a[2:], b[2:]) for a, b in zip(then.execute(apps).fetchall(), db.execute(apps).fetchall(), strict=True) if a != b]
        assert other == [(("late", "active", f"rel-{unproved}"), ("late", "active", f"rel-{known}"))], other
        report, point, until_, incident = db.execute("SELECT report, recovery_point, journal_until, incident_at FROM platform.recoveries").fetchone()
        newest = then.execute("SELECT max(observed_at) FROM platform.observations").fetchone()[0]
    assert until_ < newest and point <= until_ and abs((incident - lost_at).total_seconds()) < 1, (until_, newest, point, incident)
    evidence("report.json").write_text(json.dumps(report, indent=1))

    # The other stores: a new epoch, the record that was missing, and a mirror that has the merge.
    ledger = lambda name: json.loads(run("git", "-C", platform.journal.store / "ledger.git", "show", f"main:{name}"))
    assert (ledger("epoch.json")["epoch"], ledger("epoch.json")["previous"]) == (settings()["epoch"], epoch) and settings()["mode"] == "restricted", settings()
    record = ledger(f"merges/{beta.name}/{proved}.json")
    assert (record["merge_commit"], record["reviewer"], record["requester"]) == (mains[beta.name], now[proved][-4], now[proved][5]), record
    assert mains[beta.name] in heads(platform.journal.store / "mirrors" / f"{beta.name}.git") and mains[alpha.name] not in heads(platform.journal.store / "mirrors" / f"{alpha.name}.git")
    one(said, "lost", f"operation {lost}", f"proposal {lost_number}")
    one(said, "lost", f"operation {slow}")
    one(said, "to do", mains[alpha.name][:12], "make put-back")
    one(said, "done", image["new"].digest)

    # The first command has told the truth about all of it.
    did = [*lines(line_said(), "done"), *lines(said, "done")]
    assert set(planned) == set(did), set(planned) ^ set(did)
    return f"{len(now) - len(merged(OLD))} merges came back, {half - len(merged(OLD))} of them before the interruption"


@check("what nobody can prove keeps the platform closed until it is undone, and everything else goes on")
def _():
    _, _, status, reopen = steps("restore")
    assert alpha.name in follow(status, vera)
    closed = vera.sanad("admin", "open", "--comment", "x", ends=6)
    assert f"main of {alpha.name}" in closed["detail"], closed
    follow(f"make put-back TENANT={alpha.name}", vera)
    opens()
    for tenant, operation in ((alpha, second), (alpha, new), (alpha, again), (beta, later), (beta, proved)):
        tenant.reach(operation, "Ready")
    states = {o: platform.journal.state(o) for o in (first, gone, away, slow)}
    assert {(s["state"], s["reason"]) for s in states.values()} == {("Superseded", "outcome_lost")}, states
    alpha.reach(known, "Superseded", "replaced_by_admin_change")    # by the merge that nobody can prove, until that was undone
    until(lambda: alpha.forge.proposal(lost_number)["state"] == "closed", "the proposal of the lost request to be closed", 60)
    for tenant, app in ((alpha, "web"), (alpha, "old"), (alpha, "late"), (alpha, "new"), (beta, "api"), (beta, "pay")):
        tenant.health(app, "Ready", timeout=120)
    answers = asks.since(went)
    assert None not in answers and set(answers) == {"a"}, f"the app did not answer every time: {answers}"
    return f"{sum(answers.values())} requests to an app since the loss, and all were answered"


@check("a client that asks again gets its old operation, or hears that the request is lost, and nothing is done twice")
def _():
    count = lambda: platform.operator("SELECT count(*) FROM platform.operations")[0][0]
    before = count()
    status, answer = alpha.developer.request(*request, epoch=journals.EPOCH)
    assert (status, answer.get("id")) == (200, first), answer
    status, answer = alpha.developer.request(*lost_request, epoch=journals.EPOCH)
    assert (status, answer["code"]) == (409, "recovery_reconciliation_required"), answer
    assert count() == before
    status, answer = alpha.developer.request(*lost_request[:2])      # somebody has looked, and sends it as a new request
    assert status == 202, answer
    alpha.approve(answer["id"])
    alpha.reach(answer["id"], "Ready")


@check("an image that the registry had lost is there again, with its signature and its provenance")
def _():
    headers, _ = images.call("GET", f"/v2/{image['new'].repository}/manifests/sha256:{image['new'].digest}", Accept=images.MANIFEST + ", application/vnd.docker.distribution.manifest.v2+json")
    assert headers["Docker-Content-Digest"] == f"sha256:{image['new'].digest}"
    more = alpha.change("new", image["new"], replicas=3)             # the merge service checks both again
    alpha.approve(more)
    alpha.reach(more, "Ready")


# --- the forge ---------------------------------------------------------------------------
@check("a forge that came back from a copy gets its history again. Its proposals need a new approval, and a reused account counts for nobody")
def _():
    waits, approved, newer = alpha.change("web", image["web"], ROUND=4), beta.change("pay", image["web-2"], ROUND=4), beta.change("api", image["web"], ROUND=4)
    alpha.reach(waits, "AwaitingApproval"), beta.reach(approved, "AwaitingApproval")
    older = beta.forge.main()
    beta.approve(newer)
    beta.reach(newer, "Ready")
    platform.merge_service.stop()
    beta.approve(approved)
    number = platform.journal.state(approved)["number"]
    main = {t.name: t.forge.main() for t in (alpha, beta)}
    stop()
    follow("make hold-syncs", vera)                                 # make restore begins with this
    until(lambda: release(beta, "api") == f"rel-{newer}", "the last release in the cluster", 60)

    # The copy was made before beta's last merge, before the repository of alpha, and before the account of somebody else.
    forge.must(forge.api(forge.OPERATOR, "DELETE", f"/repos/{alpha.forge.repo}"))
    forge.must(forge.api(forge.OPERATOR, "DELETE", f"/repos/{beta.forge.repo}/branch_protections/%7Bmain%7D"))
    beta.forge.push(forge.OPERATOR, f"+{older}:refs/heads/main")
    until(lambda: beta.forge.main() == older, "the old main", 20, 0.2)
    zoe = platform.journal.one("operator", "INSERT INTO platform.principals (issuer, subject, name) VALUES ('lab', 'zoe', 'zoe') RETURNING id")
    platform.operator("INSERT INTO platform.forge_accounts VALUES (%s, %s, 'zoe')", platform.numbers["guest"], zoe)
    (platform.data / "forge-copy").write_text(f"{datetime.datetime.now(datetime.timezone.utc):%Y-%m-%dT%H:%M:%SZ}\n")
    time.sleep(30)
    assert release(beta, "api") == f"rel-{newer}", "an app went back to the release of the copy"

    said = recover("the disk with the forge failed")
    one(said, "done", f"the repository of {alpha.name}", "from its mirror")
    one(said, "done", f"main of {beta.name} has 1 merges again")
    one(said, "done", f"approval of {beta.maintainer}", f"proposal {number} ")
    one(said, "done", "made again", waits)
    one(said, "done", "belongs to zoe", "another one with that number")
    assert not [x for x in lines(said, "lost") if "entry of the journal" in x], "nothing in the journal is lost"
    assert not (platform.data / "forge-copy").exists()
    assert {t.name: t.forge.main() for t in (alpha, beta)} == main, "main is not what it was"
    assert platform.operator("SELECT count(*) FROM platform.forge_accounts WHERE principal_id = %s", zoe)[0][0] == 0
    beta.forge.fetch()
    commit = beta.forge.local.commit(beta.forge.local.git("rev-parse", main[beta.name] + "^{tree}"), [main[beta.name]], "Somebody tries it\n", "rita", int(time.time()))
    assert beta.forge.push("rita", f"{commit}:refs/heads/main", check=False).returncode != 0, "main of beta is not protected"

    alpha_setup.run()                                               # make tenant, as the command has said
    start()
    opens()
    beta.reach(approved, "AwaitingApproval")
    until(lambda: platform.journal.state(waits)["state"] == "AwaitingApproval", "the proposal to be made again", 60)
    time.sleep(10)
    assert (platform.journal.state(waits)["state"], platform.journal.state(approved)["state"]) == ("AwaitingApproval",) * 2, "an old approval counted"
    alpha.approve(waits), beta.approve(approved)
    alpha.reach(waits, "Ready"), beta.reach(approved, "Ready")
    for tenant, app in ((alpha, "web"), (beta, "api"), (beta, "pay")):
        tenant.health(app, "Ready", timeout=120)


# --- the recovery store ------------------------------------------------------------------
@check("the ledger and the mirrors come back from what has survived, and two ledgers that contradict each other stop everything")
def _():
    stop()
    store, away_ = platform.journal.store, platform.data / "lost"
    away_.mkdir()
    ledger = store / "ledger.git"
    git = lambda *words: run("git", "-C", ledger, *words)
    whole = git("rev-parse", "main")
    main = {t.name: t.forge.main() for t in (alpha, beta)}

    git("update-ref", "refs/heads/main", f"{whole}~3")              # somebody has put an older copy into its place
    said = recover("the recovery store came back from an old copy")
    one(said, "done", "the recovery store has the whole ledger again")
    assert git("merge-base", "--is-ancestor", whole, "main") == ""

    shutil.move(ledger, away_), shutil.move(store / "mirrors", away_)
    said = recover("the recovery store is a new one")
    one(said, "done", "the recovery store has the whole ledger again")
    for tenant in (alpha, beta):
        one(said, "done", f"the mirror of {tenant.name} holds every merge")
        assert heads(store / "mirrors" / f"{tenant.name}.git") == f"refs/heads/main {main[tenant.name]}", tenant.name
    assert int(settings()["epoch"].split("-")[0]) == 5, settings()

    # Nobody can tell which of these two is right.
    before, whole = settings(), git("rev-parse", "main")
    other = git("-c", "user.name=somebody", "-c", "user.email=somebody@platform.invalid", "commit-tree", f"{whole}^{{tree}}", "-p", f"{whole}~1", "-m", "Another history")
    git("update-ref", "refs/heads/main", other)
    said = recover("two ledgers", code=2)
    assert "diverged" in said and "recovery approver" in said and settings() == before and git("rev-parse", "main") == other, said
    git("update-ref", "refs/heads/main", whole)

    # No copy at all: nothing can be proved, so nothing is done.
    hidden = [ledger, platform.data / "merge-service" / "ledger.git", platform.data / "recover" / "ledger.git"]
    for folder in hidden:
        folder.rename(folder.with_suffix(".hidden"))
    said = recover("no ledger", code=2)
    assert "no copy of it has survived" in said and settings() == before, said
    for folder in hidden:
        shutil.rmtree(folder, ignore_errors=True)
        folder.with_suffix(".hidden").rename(folder)


@check("after all of that, a new change in both tenants gets from the request to Ready")
def _():
    start()
    opens()
    began = time.monotonic()
    last = [(alpha, alpha.change("web", image["web-2"], ROUND=5)), (beta, beta.change("api", image["web-2"], ROUND=5))]
    for tenant, operation in last:
        tenant.approve(operation)
    for tenant, operation in last:
        tenant.reach(operation, "Ready")
    known = run("git", "-C", platform.journal.store / "ledger.git", "ls-tree", "-r", "--name-only", "main", "merges/").split()
    recorded = {str(uuid.UUID(name.rsplit("/", 1)[1][:-5])) for name in known}
    assert recorded == set(merged(platform.journal.name)), recorded ^ set(merged(platform.journal.name))
    return f"{time.monotonic() - began:.0f} s, and the ledger and the journal know the same {len(recorded)} merges"


@check("without any copy of the journal, every merge comes back from the ledger and the mirrors, and work goes on")
def _():
    stop()
    before = {i: row[2:] for i, row in merged(platform.journal.name).items()}      # a tenant gets a new number
    approved = lambda: platform.operator("SELECT t.name, a.lifecycle_id, a.name, a.lifecycle_state, a.approved_release FROM platform.applications a "
                                         "JOIN platform.tenants t ON t.id = a.tenant_id WHERE approved_release IS NOT NULL ORDER BY 1, 2")
    apps = approved()
    copy(None, platform.journal.name)
    said = run(lab.BIN / "platform-setup", "-database", f"postgres://postgres@{journals.ADDRESS}/{platform.journal.name}", "-database-password-file", lib.ROOT / "lab/secrets/database",
               "-logins", lib.ROOT / "lab/secrets/journal", "-ledger", platform.journal.store / "ledger.git")
    assert "nobody can write, because the ledger knows more than this journal" in said, said
    alpha_setup.run(), beta_setup.run()                             # make tenant
    said = recover("the disk with the database failed, and there was no copy")
    assert "There was no copy of the journal, so every request that was not merged is lost." in said, said
    now = {i: row[2:] for i, row in merged(platform.journal.name).items()}
    assert now == before, {i: (before.get(i), now.get(i)) for i in {*before, *now} if before.get(i) != now.get(i)}
    assert approved() == apps, (approved(), apps)

    start()
    follow('make administrators NAMES="vera"', vera)
    opens()
    for tenant, app in ((alpha, "web"), (alpha, "old"), (alpha, "late"), (alpha, "new"), (beta, "api"), (beta, "pay")):
        tenant.health(app, "Ready", timeout=120)
    until(lambda: platform.operator("SELECT count(*) FROM platform.operations WHERE closed_at IS NULL") == [(0,)], "every operation that came back to end", 120)
    again = [lab.Tenant.known(platform, t.name, ("dana",), ("mona", "rita")) for t in (alpha, beta)]
    last = [(t, t.change(app, image["web"], ROUND=6)) for t, app in zip(again, ("web", "api"))]
    for tenant, operation in last:
        tenant.approve(operation)
    for tenant, operation in last:
        tenant.reach(operation, "Ready")
    return f"{len(now)} merges are equal in every field"


@check("no output holds a password or a token, and no process has crashed")
def _():
    text = "".join(file.read_text() for file in lib.EVIDENCE.glob("*") if file.suffix in (".log", ".txt", ".json"))
    hidden = [forge.key(name.name) for name in forge.KEYS.iterdir()] + [lib.secret("forge-admin"), lib.secret("database")] + [journals.password(p) for p in journals.LOGINS]
    assert not [1 for one in hidden if one in text], "a secret is in the output"
    crashed = [line for line in text.splitlines() if re.match(r"panic:|fatal error:", line)]
    assert not crashed, crashed


if __name__ == "__main__":
    lib.main()
