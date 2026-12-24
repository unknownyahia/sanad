#!/usr/bin/env python3
"""Package 2.6: the merge service, killed and delayed at every step of a merge.

    tests/m2/m2_06_merge_service.py            # needs `make lab` and `make services`, about 15 minutes

It runs with the lab's forge, database, registry and cluster. The ledger and the mirrors are
in a local folder behind Git's own server, so that every step on the way to them can be cut
as well. cut.py explains how the service is interrupted at an exact message.

The merge timeout is 3 seconds here and not 60. M0-06 has measured that a merge whose call
was cut appears after 0.34 seconds at most.
"""
import concurrent.futures
import contextlib
import datetime
import hmac
import http.client
import itertools
import json
import pathlib
import queue
import shutil
import tempfile
import threading
import time

import yaml

import lab                                      # first: it makes the helpers of M0 importable
import cut as cuts
import images
from lab import cut_everywhere, forge, journals, until
from lib import check, evidence, kubectl, main, run, secret
from test_ledger import MERGE_FIELDS, git

places, threads = [], concurrent.futures.ThreadPoolExecutor(8)


# --- the scene ------------------------------------------------------------------
class Service(journals.MergeService):
    """A merge service with a name of its own for its log."""

    def __init__(self, name, *tenants, **options):
        self.name = name
        super().__init__(tenants[0].journal if tenants else journal, WORK / name, tenants=",".join(t.name for t in tenants), interval="100ms", merge_timeout="3s", **options)

    def start(self, name=None, **options):
        self.before = evidence(f"merge-service-{self.name}.log").stat().st_size if evidence(f"merge-service-{self.name}.log").exists() else 0
        return super().start(name or f"merge-service-{self.name}.log", **options)

    def said(self, message):
        """The lines with this message since the last start."""
        return [e for text in self.log.read_text()[self.before:].splitlines() if text.startswith("{") for e in [json.loads(text)] if e["msg"] == message]


@contextlib.contextmanager
def running(service, **options):
    service.start(**options)
    try:
        yield service
    finally:
        service.stop()


def through(line, name, *tenants, **options):
    """A service that reaches everything through the proxies."""
    store = f"git://{line.address('store')}"
    return Service(name, *tenants, forge=f"http://{line.address('forge')}", kubernetes=f"http://{line.address('cluster')}", kubernetes_ca="",
                   database=f"postgres://{journals.LOGINS['merge_service']}@{line.address('database')}/{tenants[0].journal.name}",
                   ledger=f"{store}/ledger.git", mirrors=f"{store}/mirrors", **options)


def signed_images():
    """Prepares signed images in the background, because signing takes most of a second."""
    ready = queue.Queue(maxsize=12)

    def work(who):
        for n in range(1000):
            try:
                ready.put(images.Image(f"{who}-{n}").digest)
            except Exception as exc:                    # the registry is away in one of the checks
                print(f"      no new image: {str(exc)[:80]}", flush=True)
                time.sleep(2)
    for who in range(3):
        threading.Thread(target=work, args=(who,), daemon=True).start()
    return ready.get


def request(t, app, kind="create", base=None, image="1" * 64, approve=True, **changes):
    """A request whose proposal the maintainer has approved. Returns the ID of its operation."""
    operation = t.journal.accept(t.id, app, t.dana, kind, base, image, **changes)
    number, _ = t.journal.prepare(t, operation)
    until(lambda: t.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.02)
    if approve:
        forge.must(t.review("mona", number))
    return str(operation)


def new_tenant(name, alone=False):
    """With alone, the tenant gets a journal and a ledger that nobody else writes to."""
    t = forge.Tenant(f"ms-{name}-{forge.RUN}", {"dana": "write", "mona": "write", "guest": "write", "git-worker": "write", "merge-service": "write"})
    t.journal, t.dana, reviewer = scene(f"m2_06_{name}") if alone else (journal, dana, mona)
    t.id = t.journal.tenant(t, developer=[t.dana], maintainer=[reviewer])
    t.journal.recovery()
    return t


def scene(name):
    """A new journal with the two people."""
    book = journals.database(name)
    return book, book.person("dana", people["dana"]), book.person("mona", people["mona"])


def closed(book, operation, state="Ready"):
    """Ends an operation as the observer would, which does not take part here."""
    with lab.owner(book) as db:
        db.execute("ALTER TABLE platform.operations DISABLE TRIGGER USER")
        db.execute("UPDATE platform.operations SET state = %s, closed_at = now() WHERE id = %s", [state, operation])
        db.execute("ALTER TABLE platform.operations ENABLE TRIGGER USER")


# --- what has to be true at the end --------------------------------------------------
def listed(name, namespace="platform-system"):
    return json.loads(kubectl("get", "configmap", name, "-n", namespace, "-o", "json")).get("data") or {}


def recorded(book, path):
    """A record of the ledger, as the reference reads it."""
    return json.loads(git(book.store / "ledger.git", "show", f"main:{path}"))


def is_syncing(operation, book=None):
    return (book or journal).state(operation)["state"] == "Syncing"


def right(t, operation):
    """The one correct end of a merge: once on main, once in the ledger, in the mirror, and known to admission."""
    kind, app, life, state, digest, claim, head, commit = t.journal.sql("operator", """
        SELECT type, app_name, lifecycle_id, state, right(spec ->> 'image', 64), merge_claim, proposal_head, merge_commit FROM platform.operations WHERE id = %s""", operation)[0]
    assert (state, claim) == ("Syncing", False), (state, claim)
    events = [to for to, in t.journal.sql("operator", """SELECT to_state FROM platform.operation_events
        WHERE operation_id = %s AND from_state IS DISTINCT FROM to_state ORDER BY sequence""", operation)]
    assert events.count("Approved") == 1, events
    t.fetch()
    merges = [line.split() for line in t.local.git("log", "--first-parent", "--format=%H %P", "main").splitlines()]
    assert [m[0] for m in merges if m[2:] == [head]] == [commit], "main has not exactly one merge of the reviewed head"
    file = yaml.safe_load(t.local.git("show", f"{commit}:apps/{app}.yaml"))
    assert file["spec"]["release"]["id"] == f"rel-{operation}", file
    mirror = t.journal.store / "mirrors" / f"{t.name}.git"
    assert git(mirror, "merge-base", "--is-ancestor", commit, "main", check=False).returncode == 0, "the mirror lacks the merge"
    record = recorded(t.journal, f"merges/{t.name}/{operation}.json")
    assert set(record) == MERGE_FIELDS and (record["merge_commit"], record["reviewed_head"], record["operation"]) == (commit, head, operation), record
    times = git(t.journal.store / "ledger.git", "log", "--format=%s", "main").splitlines().count(f"Merge {operation}")
    assert times == 1, f"the ledger has {times} records of the merge"
    expected = "retired" if kind == "decommission" else "active"
    assert recorded(t.journal, f"lifecycles/{t.name}/{life}.json")["state"] == expected
    assert listed("app-lifecycles", t.name)[life] == f"{app}:{expected}", listed("app-lifecycles", t.name)
    if kind != "decommission":
        assert recorded(t.journal, f"images/{digest}.json")["state"] == listed("image-decisions")[digest] == "approved"
        assert record["image_digests"] == [digest]
    else:
        assert record["image_digests"] == [] and file["spec"]["lifecycle"]["state"] == "Decommissioned"


@check("a request with an approval is merged, kept in the recovery store, and known to admission")
def _():
    global journal, dana, mona, alpha, image, people
    journals.MergeService.build()
    people = forge.accounts("dana", "mona", "guest", "git-worker", "merge-service")
    journal, dana, mona = scene("m2_06")
    image = signed_images()
    alpha = new_tenant("alpha")
    operation = request(alpha, "first", image=image())
    with running(Service("alpha", alpha)):
        started = time.monotonic()
        until(lambda: is_syncing(operation), "the record", 30, 0.02)
        took = time.monotonic() - started
    right(alpha, operation)
    return f"{took:.1f} s after the start"


# --- killed and delayed ---------------------------------------------------------------
def interrupted(t, what, begin, act, count):
    """Interrupts the service at every message of a merge in this tenant."""
    line, helper = cut_everywhere(t.journal), Service(f"{what}-helper", t)

    def fresh():
        shutil.rmtree(WORK / what, ignore_errors=True)              # so that every run needs the same steps
        (WORK / what).mkdir()
        return begin()

    hit = cuts.every_step(line, through(line, what, t), fresh, lambda op: is_syncing(op, t.journal), lambda op: right(t, op), lambda _: running(helper), act)
    places.extend(f"{what}, {act} at {times}. {message}" for message, times in hit)
    places.extend(f"{what}, came only by chance and never again: {times}. {message}" for message, times in line.chance)
    count[what] = f"{len(hit)} steps, and {len(line.chance)} repetitions that never came again"
    return hit


def creates(t):
    numbers = iter(range(1, 10_000))
    return lambda: request(t, f"app-{next(numbers)}", image=image())


def decommissions(t):
    """Each run removes another app. They are made forty at a time."""
    numbers, left = iter(range(1, 10_000)), []

    def begin():
        if not left:
            with running(Service("before", t)):
                left.extend((f"old-{n}", request(t, f"old-{n}")) for n in itertools.islice(numbers, 40))
                until(lambda: all(is_syncing(op, t.journal) for _, op in left), "the apps to be merged", 300, 0.5)
            for _, operation in left:
                closed(t.journal, operation)
        app, operation = left.pop()
        return request(t, app, "decommission", f"rel-{operation}")
    return begin


@check("killed at every step of a merge: the operation still ends in the one correct state")
def _():
    global jobs, count
    count, (kill, retire, late) = {}, [new_tenant(name, alone=True) for name in ("kill", "retire", "late")]
    jobs = [threads.submit(interrupted, kill, "create", creates(kill), "kill", count),
            threads.submit(interrupted, retire, "decommission", decommissions(retire), "kill", count),
            threads.submit(interrupted, late, "delayed", creates(late), "freeze", count)]
    messages = {message for message, _ in jobs[0].result()}
    for part in ("start_merge", "POST /pulls/N/merge", "read /ledger.git", "push to /ledger.git", "PATCH /api/vN/namespaces/platform-system", "app-lifecycles", "/mirrors/"):        # cut.py writes N for every number
        assert any(part in m for m in messages), f"no step with {part}: {sorted(messages)}"
    return count["create"]


@check("the same for the removal of an app")
def _():
    jobs[1].result()
    return count["decommission"]


@check("delayed at every step until another service has finished the work: still the one correct state")
def _():
    jobs[2].result()
    return count["delayed"]


# --- everything that can keep a merge waiting ------------------------------------------
def reason(operation):
    now = journal.state(operation)
    return now["state"], now["reason"]


def shown(t, operation):
    """What the forge shows beside the proposal, newest first."""
    head = journal.state(operation)["head"]
    return [(s["status"], s["description"]) for s in forge.must(forge.api(forge.OPERATOR, "GET", f"/repos/{t.repo}/commits/{head}/statuses?sort=recentupdate")).json]


@check("an operation says why it waits, and the forge shows the same to the reviewers")
def _():
    waits = request(alpha, "waits", approve=False)
    with running(Service("alpha", alpha)):
        until(lambda: reason(waits) == ("AwaitingApproval", "awaiting_review"), "the reason", 20, 0.05)
        first = until(lambda: shown(alpha, waits), "the status", 10, 0.1)[0]
        assert first[0] == "pending" and "requested by dana" in first[1], first
        forge.must(alpha.review("mona", journal.state(waits)["number"], "REQUEST_CHANGES"))
        until(lambda: reason(waits) == ("Rejected", "rejected_by_reviewer"), "the rejection", 20, 0.05)
        actor = journal.one("operator", "SELECT actor FROM platform.operation_events WHERE operation_id = %s AND to_state = 'Rejected'", waits)
        assert actor == str(mona), f"the audit trail names {actor}"
        last = until(lambda: next((s for s in shown(alpha, waits) if s[0] == "failure"), None), "the last status", 10, 0.1)
    return f"{first[1]!r}, then {last[1]!r}"


@check("the rules in force count, and not those of the moment when the request was accepted")
def _():
    operation = request(alpha, "rules")
    journal.sql("operator", "UPDATE platform.tenants SET quota_pods = 1 WHERE id = %s", alpha.id)
    with running(Service("alpha", alpha)):
        until(lambda: reason(operation) == ("AwaitingApproval", "policy_blocked"), "the refusal", 20, 0.05)
        time.sleep(1)
        events = journal.one("operator", "SELECT count(*) FROM platform.operation_events WHERE operation_id = %s", operation)
        assert events == 4, f"{events} events, although nothing has changed"
        journal.sql("operator", "UPDATE platform.tenants SET quota_pods = 30 WHERE id = %s", alpha.id)
        until(lambda: is_syncing(operation), "the merge", 20, 0.05)
    right(alpha, operation)


@check("while the registry is away, only the operation with the new image waits")
def _():
    new, known = request(alpha, "new", image=image()), request(alpha, "known")
    run("docker", "stop", "sanad-registry")
    try:
        with running(Service("alpha", alpha)):
            until(lambda: is_syncing(known), "the merge with the approved image", 60, 0.05)
            until(lambda: reason(new) == ("AwaitingApproval", "image_unverified"), "the reason", 60, 0.05)
            run("docker", "start", "sanad-registry")
            until(lambda: is_syncing(new), "the other merge", 60, 0.05)
    finally:
        run("docker", "start", "sanad-registry")
    right(alpha, new)
    right(alpha, known)


@check("while the recovery store is away, nothing more merges, and everything goes on by itself afterwards")
def _():
    line = cut_everywhere(journal)
    service, first = through(line, "outage", alpha), request(alpha, "before-the-outage")
    line.start(service, ("from the forge: the answer to POST /pulls/N/merge", 1), "freeze")
    until(line.acted.is_set, "the merge", 30, 0.01)
    line.away.add("store")
    line.release()
    until(lambda: reason(first) == ("Approved", "evidence_pending"), "the reason", 30, 0.05)
    # A removal needs no decision about an image, so only the missing record can stop it.
    old = journal.sql("operator", "SELECT id::text FROM platform.operations WHERE app_name = 'first'")[0][0]
    closed(journal, old)
    second = request(alpha, "first", "decommission", f"rel-{old}")
    until(lambda: reason(second) == ("AwaitingApproval", "evidence_pending"), "the second one to wait", 30, 0.05)
    time.sleep(1)
    before = reason(second)
    line.away.clear()
    until(lambda: is_syncing(first) and is_syncing(second), "both records", 30, 0.05)
    service.stop()
    right(alpha, first)
    right(alpha, second)
    return f"until then the second one was {before[0]}"


@check("after a change outside the platform nothing merges, until main has its recorded content again")
def _():
    operation = request(alpha, "outside")
    recorded_main = alpha.fetch()
    protection = f"/repos/{alpha.repo}/branch_protections"
    forge.must(forge.api(forge.OPERATOR, "DELETE", protection + "/%7Bmain%7D"))
    stranger = alpha.new_commit("stranger", parent=recorded_main)
    alpha.push(forge.OPERATOR, f"{stranger}:refs/heads/main")
    with running(Service("alpha", alpha)) as service:
        until(lambda: reason(operation) == ("AwaitingApproval", "outside_change"), "the reason", 20, 0.05)
        assert service.said("main was changed outside the platform")[0]["alert"] == "outside_change"
        back = alpha.local.commit(alpha.local.git("rev-parse", recorded_main + "^{tree}"), [stranger], "Put main back\n", forge.OPERATOR, int(time.time()))
        alpha.push(forge.OPERATOR, f"{back}:refs/heads/main")
        forge.must(forge.api(forge.OPERATOR, "POST", protection, forge.rule(["mona"])))
        until(lambda: is_syncing(operation), "the merge", 30, 0.05)
    right(alpha, operation)


def write_mode():
    return journal.sql("operator", "SELECT write_mode, mode_reason FROM platform.platform_state")[0]


def reopen():
    journal.sql("operator", "UPDATE platform.platform_state SET write_mode = 'open', mode_reason = NULL")


@check("a merge that nobody has validated switches the whole platform to restricted mode, until the operator has put main back")
def _():
    beta, gamma = new_tenant("beta"), new_tenant("gamma")
    line = cut_everywhere(journal)
    service, operation, elsewhere = through(line, "invalid", beta, gamma), request(beta, "web"), request(gamma, "web", approve=False)
    line.start(service, ("to the forge: POST /pulls/N/merge", 1), "freeze")
    until(line.acted.is_set, "the merge call", 30, 0.01)
    # An administrator takes the protection away and changes main while the merge is on its way.
    forge.must(forge.api(forge.OPERATOR, "DELETE", f"/repos/{beta.repo}/branch_protections/%7Bmain%7D"))
    beta.push(forge.OPERATOR, f"{beta.new_commit('stranger')}:refs/heads/main")
    line.release()
    until(lambda: reason(operation) == ("ReconciliationRequired", "outside_change"), "the verdict", 60, 0.05)
    mode, why = write_mode()
    assert mode == "restricted" and beta.name in why, (mode, why)
    forge.must(gamma.review("mona", journal.state(elsewhere)["number"]))
    until(lambda: reason(elsewhere) == ("AwaitingApproval", "restricted_mode"), "the other tenant to wait", 30, 0.05)
    service.stop(kill=True)
    reopen()                                    # too early: main still holds the merge
    with running(Service("invalid-again", beta, gamma)):
        until(lambda: write_mode()[0] == "restricted", "the next process to see it as well", 60, 0.05)
        until(lambda: reason(operation) == ("ReconciliationRequired", "outside_change"), "the reason", 10, 0.05)
    # The way out: main gets its recorded content and its rule again, and the request is closed.
    back = beta.local.commit(beta.local.git("rev-parse", f"{beta.first}^{{tree}}"), [beta.fetch()], "Put main back\n", forge.OPERATOR, int(time.time()))
    beta.push(forge.OPERATOR, f"{back}:refs/heads/main")
    forge.must(forge.api(forge.OPERATOR, "POST", f"/repos/{beta.repo}/branch_protections", forge.rule(["mona"])))
    assert journal.one("operator", "SELECT platform.move_operation(%s, 'ReconciliationRequired', 'Conflict', 'base_changed', 'operator', %s)", operation, json.dumps({"main_commit": back}))
    reopen()
    with running(Service("invalid-over", beta, gamma)):
        again = request(beta, "web")
        until(lambda: is_syncing(elsewhere) and is_syncing(again), "both tenants' merges", 60, 0.05)
    right(gamma, elsewhere)
    right(beta, again)
    return why


@check("a notification from the forge makes the next look come at once, and only if it is signed")
def _():
    key = journals.ROOT / "lab" / "m0" / f"notification-{forge.RUN}"
    key.touch(mode=0o600)
    key.write_text(journals.uuid7().hex)

    def notify(body, secret):
        line = http.client.HTTPConnection("127.0.0.1", 18082, timeout=10)
        line.request("POST", "/notifications", body, {"X-Forgejo-Signature": hmac.new(secret.encode(), body, "sha256").hexdigest()})
        return line.getresponse().status
    body = json.dumps({"repository": {"full_name": alpha.repo}}).encode()
    service = Service("notified", alpha, listen="127.0.0.1:18082", notification_secret_file=key)
    with running(service, interval="1h"):
        until(lambda: notify(b"{}", "wrong") == 401, "the listener", 20, 0.05)
        time.sleep(2)                               # the first look is over
        operation = request(alpha, "notified")
        assert notify(body, "wrong") == 401
        time.sleep(2)
        before = reason(operation)
        started = time.monotonic()
        assert notify(body, key.read_text()) == 204
        until(lambda: is_syncing(operation), "the merge", 20, 0.02)
        took = time.monotonic() - started
    key.unlink()
    assert before == ("AwaitingApproval", None), before
    right(alpha, operation)
    return f"{took:.1f} s"


@check("a new tenant is looked after without a restart, and a damaged list is corrected at the next start")
def _():
    service = Service("all")
    del service.options["tenants"]
    with running(service):
        time.sleep(1)
        delta = new_tenant("delta")
        operation = request(delta, "web")
        until(lambda: is_syncing(operation), "the merge", 30, 0.05)
    right(delta, operation)
    life = f"lc-{operation}"
    revoked = image()
    journal.ledger.record_image(revoked, "approved", signer="release.pub")
    journal.ledger.record_image(revoked, "revoked", reason="test")
    kubectl("patch", "configmap", "app-lifecycles", "-n", delta.name, "--type=merge", "-p", json.dumps({"data": {life: "web:retired"}}))
    kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p", json.dumps({"data": {revoked: "approved"}}))
    with running(service):
        until(lambda: listed("app-lifecycles", delta.name)[life] == "web:active" and listed("image-decisions")[revoked] == "revoked", "both corrections", 30, 0.1)


@check("an old copy in the place of the ledger stops all new work, while the service runs and when it starts")
def _():
    remote, old = journal.store / "ledger.git", journal.store / "old.git"
    shutil.copytree(remote, old)
    first = request(alpha, "newer", image=image())
    service = Service("alpha", alpha).start()
    until(lambda: is_syncing(first), "the merge", 30, 0.05)
    second = request(alpha, "too-late", image=image(), approve=False)
    remote.rename(journal.store / "newest.git")
    old.rename(remote)
    forge.must(alpha.review("mona", journal.state(second)["number"]))
    until(lambda: write_mode()[0] == "restricted", "the running service to notice", 30, 0.05)
    said = [write_mode()[1]]
    service.stop()
    assert journal.state(second)["state"] == "AwaitingApproval", journal.state(second)
    reopen()
    service.start()
    assert service.process.wait(30) == 1, "it goes on with an old ledger"
    assert write_mode()[0] == "restricted", write_mode()
    said.append(write_mode()[1])
    remote.rename(old)
    (journal.store / "newest.git").rename(remote)
    reopen()
    with running(service):
        until(lambda: is_syncing(second), "the merge with the right ledger", 30, 0.05)
    right(alpha, second)
    return "; ".join(said)


@check("a journal that has lost everything gets its merged operations back from the ledger and Git")
def _():
    fresh = journals.database("m2_06_restored")
    with lab.owner(journal) as old, lab.owner(fresh) as new:
        for table in ("principals", "tenants"):
            rows = old.execute(f"SELECT * FROM platform.{table}").fetchall()
            for row in rows:
                new.execute(f"INSERT INTO platform.{table} VALUES ({', '.join(['%s'] * len(row))})", row)
        new.execute("UPDATE platform.platform_state SET write_mode = 'recovery'")
        fields = """tenant_id, app_name, lifecycle_id, type, requested_by, recovery_epoch, idempotency_key, intent_hash, spec_fingerprint,
                    base_release, proposal_head, reviewer, policy_version, created_at"""
        merged = old.execute(f"""SELECT id, {fields}, spec, merge_commit FROM platform.operations o WHERE merge_commit IS NOT NULL AND tenant_id = %s
            ORDER BY (SELECT min(number) FROM platform.operation_events e WHERE e.operation_id = o.id AND to_state = 'Approved')""", [alpha.id]).fetchall()
        alpha.fetch()
        for number, *want, spec, commit in merged:
            record = recorded(journal, f"merges/{alpha.name}/{number}.json")
            in_git = yaml.safe_load(alpha.local.git("show", f"{record['merge_commit']}:apps/{record['app']}.yaml"))["spec"]
            stored = {k: v for k, v in in_git.items() if k not in ("lifecycle", "release")}
            assert stored == spec, "the spec in Git is another one"
            # An app has one open operation at a time, so an earlier one had ended before this one was accepted.
            for earlier, in new.execute("SELECT id FROM platform.operations WHERE tenant_id = %s AND app_name = %s AND closed_at IS NULL", [alpha.id, record["app"]]).fetchall():
                closed(fresh, earlier)
            assert fresh.one("operator", "SELECT platform.restore_operation(%s, %s, %s, 'operator')", alpha.id, json.dumps(record), json.dumps(stored))
            got = new.execute(f"SELECT {fields} FROM platform.operations WHERE id = %s", [number]).fetchone()
            assert list(got) == want, f"{number} came back with other values: {got} and not {want}"
            seconds = int(alpha.local.git("log", "-1", "--format=%ct", commit))
            assert datetime.datetime.fromisoformat(record["merged_at"]).timestamp() == seconds, record
            assert fresh.one("operator", "SELECT platform.move_operation(%s, 'ReconciliationRequired', 'Approved', NULL, 'operator', %s)", number,
                             json.dumps({"merge_commit": record["merge_commit"], "merge_tree": alpha.local.git("rev-parse", commit + "^{tree}")}))
        for what in ("SELECT merge_commit FROM platform.last_merge WHERE tenant_id = %s",
                     "SELECT lifecycle_id, name, lifecycle_state, approved_release FROM platform.applications WHERE tenant_id = %s AND approved_release IS NOT NULL ORDER BY 1"):
            assert old.execute(what, [alpha.id]).fetchall() == new.execute(what, [alpha.id]).fetchall(), what
    return f"{len(merged)} operations, equal in every field that was accepted or reviewed"


@check("no log holds a token or a password, and no process crashed")
def _():
    text = "".join(file.read_text() for file in lab.lib.EVIDENCE.glob("merge-service-*.log"))
    tokens = [forge.key("merge-service.token"), secret("cluster/merge-service"), journals.password("merge_service"), secret("cosign/password")]
    assert not any(token in text for token in tokens) and "Basic " not in text and "Bearer " not in text, "a secret is in a log"
    assert "panic" not in text and "goroutine" not in text
    evidence("steps.txt").write_text("\n".join(places) + "\n")
    return f"{text.count(chr(10))} lines"


if __name__ == "__main__":
    WORK = pathlib.Path(tempfile.mkdtemp(prefix="sanad-m2-06-"))
    main()
