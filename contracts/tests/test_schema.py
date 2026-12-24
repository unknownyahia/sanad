#!/usr/bin/env python3
"""Tests the migrations of the journal against a real PostgreSQL server (17 or newer).

    pip install "psycopg[binary]"
    python3 contracts/tests/test_schema.py postgresql://postgres@127.0.0.1:5432/postgres

Creates a scratch database, runs the migrations and every check, and drops the
database. Exits non-zero if any check fails.
"""
import contextlib
import json
import os
import pathlib
import random
import sys
import threading
import time
import uuid

import psycopg
from psycopg import errors, sql

from test_ledger import MERGE_FIELDS

MIGRATIONS = sorted((pathlib.Path(__file__).resolve().parents[2] / "migrations").glob("*.sql"))
OLD_EPOCH, EPOCH = "1-" + "a" * 32, "2-" + "b" * 32
# Any value satisfies the evidence keys here. The schema checks that they exist.
FULL = {k: "x" for k in ("main_commit", "merge_commit", "merge_tree", "argo_revision", "argo_result",
                         "workload", "app_uid", "replica_set_uid", "replicas", "ledger_commit", "replaced_by",
                         "proposal_head", "reviewed_head", "merge_base", "policy_version")}
FULL["proposal_number"] = 7

results = []


def migrate(conn):
    """What `make database` does with an empty database. conn has to be in autocommit mode."""
    for file in MIGRATIONS:
        conn.execute(file.read_text())


def check(name):
    def wrap(fn):
        def run():
            try:
                detail = fn()
                results.append(True)
                print(f"pass  {name}" + (f"  ({detail})" if detail else ""))
            except Exception as exc:  # report every failure, then keep going
                results.append(False)
                print(f"FAIL  {name}: {type(exc).__name__}: {str(exc).splitlines()[0] if str(exc) else exc!r}")
        run.is_check = True
        CHECKS.append(run)
        return run
    return wrap


CHECKS = []


def uuid7(age_seconds=0.0):
    ms = int((time.time() - age_seconds) * 1000)
    return uuid.UUID(int=(ms << 80) | (7 << 76) | (random.getrandbits(12) << 64) | (2 << 62) | random.getrandbits(62))


def connect(login=None, autocommit=True, **more):
    """A session of the database's owner, or of another login."""
    conn = psycopg.connect(DSN, autocommit=autocommit, **({"user": login} if login else {}), **more)
    conn.execute("SET search_path = platform")
    return conn


def one(conn, sql, *args):
    row = conn.execute(sql, args).fetchone()
    return row[0] if row and len(row) == 1 else row


def together(n, fn):
    """Runs fn(i, conn) in n threads that start at the same moment."""
    gate, out = threading.Barrier(n), [None] * n

    def work(i):
        with connect() as conn:
            gate.wait()
            try:
                out[i] = fn(i, conn)
            except Exception as exc:
                out[i] = exc
    threads = [threading.Thread(target=work, args=(i,)) for i in range(n)]
    [t.start() for t in threads]
    [t.join() for t in threads]
    broken = [o for o in out if isinstance(o, Exception)]
    if broken:
        raise broken[0]
    return out


class World:
    """One tenant with a developer who is also a maintainer, and a second maintainer."""

    def __init__(self, conn):
        name = "t" + uuid.uuid4().hex[:12]
        self.conn = conn
        self.tenant = one(conn, "INSERT INTO tenants (name, namespace, repository) VALUES (%s,%s,%s) RETURNING id",
                          name, "ns-" + name, "forge/" + name)
        self.dev, self.reviewer = (one(conn, "INSERT INTO principals (issuer, subject) VALUES ('iss', %s) RETURNING id",
                                       uuid.uuid4().hex) for _ in range(2))
        for who, role in ((self.dev, "developer"), (self.dev, "maintainer"), (self.reviewer, "maintainer")):
            conn.execute("INSERT INTO memberships VALUES (%s,%s,%s)", (self.tenant, who, role))

    def accept(self, app="web", kind="create", key=None, intent=b"i", base=None, target=None,
               fingerprint="v1:a", epoch=EPOCH, conn=None, image="x"):
        return one(conn or self.conn, "SELECT * FROM accept_operation(%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,'p1',%s)",
                   self.tenant, app, kind, self.dev, epoch, key or uuid7(), intent, json.dumps({"image": image}),
                   fingerprint, base, target)

    def state(self, op):
        return one(self.conn, "SELECT state FROM operations WHERE id=%s", op)

    def move(self, op, frm, to, evidence=None, reason=None, conn=None):
        return one(conn or self.conn, "SELECT move_operation(%s,%s,%s,%s,'test',%s)", op, frm, to, reason,
                   json.dumps(FULL if evidence is None else evidence))

    def propose(self, op, head="h1"):
        assert self.move(op, "Accepted", "PreparingChange")
        assert self.move(op, "PreparingChange", "AwaitingApproval", {"proposal_number": 1, "proposal_head": head})
        return op

    def start(self, op, head="h1", reviewer=None, conn=None):
        return one(conn or self.conn, "SELECT start_merge(%s,%s,'base',%s,'p1','merge-service')", op, head,
                   reviewer or self.reviewer)

    def close(self, op, to="Cancelled", conn=None):
        return one(conn or self.conn, "SELECT close_before_merge(%s,%s,'withdrawn','dev')", op, to)

    def merged(self, op):
        self.propose(op)
        assert self.start(op) == "started"
        assert self.move(op, "Merging", "Approved")
        return op

    def finish(self, op, to):
        self.merged(op)
        assert self.move(op, "Approved", "Syncing") and self.move(op, "Syncing", "Progressing")
        assert self.move(op, "Progressing", to)
        return op

    def approved(self, app="web"):
        return one(self.conn, "SELECT approved_release FROM applications WHERE tenant_id=%s AND name=%s "
                              "AND lifecycle_state <> 'archived'", self.tenant, app)


def expect(actual, wanted):
    assert actual == wanted, f"expected {wanted!r}, got {actual!r}"


def until(ready, seconds=10):
    """Waits for something that another session does."""
    end = time.monotonic() + seconds
    while not ready():
        assert time.monotonic() < end, f"not after {seconds} seconds"
        time.sleep(0.05)


def refused(fn, *kinds):
    try:
        fn()
    except (kinds or (errors.CheckViolation,)):
        return
    raise AssertionError("the database accepted it")


@contextlib.contextmanager
def acting_as(process):
    """Runs the shared connection as a login that belongs to one process."""
    db.execute(f"SET SESSION AUTHORIZATION platform_{process}")
    try:
        yield
    finally:
        db.execute("RESET SESSION AUTHORIZATION")


# --- acceptance ------------------------------------------------------------
@check("40 simultaneous retries of one request create one operation")
def _():
    for _ in range(10):                                    # one round alone can miss a race
        w, key = World(db), uuid7()
        out = together(40, lambda i, c: w.accept(key=key, conn=c))
        expect(len({o[0] for o in out}), 1)
        expect(sorted(o[1] for o in out), ["created"] + ["replayed"] * 39)


@check("40 simultaneous requests for one app reserve it once")
def _():
    w = World(db)
    out = [o[1] for o in together(40, lambda i, c: w.accept(conn=c))]
    expect((out.count("created"), out.count("app_operation_in_progress")), (1, 39))


@check("the reservation is an index, so even a direct insert cannot open a second operation")
def _():
    w = World(db)
    op = w.accept()[0]
    copy = """INSERT INTO operations (tenant_id, app_name, lifecycle_id, type, requested_by, recovery_epoch, idempotency_key,
              intent_hash, policy_version, deadline_at) SELECT tenant_id, app_name, lifecycle_id, 'update', requested_by,
              recovery_epoch, gen_random_uuid(), intent_hash, policy_version, deadline_at FROM operations WHERE id=%s"""
    refused(lambda: db.execute(copy, (op,)), errors.UniqueViolation)
    expect(w.close(op), "closed")
    db.execute(copy, (op,))


@check("requests for different apps do not block each other")
def _():
    w = World(db)
    expect({o[1] for o in together(20, lambda i, c: w.accept(app=f"app{i}", conn=c))}, {"created"})


@check("a reused key with a different intent is a conflict")
def _():
    w, key = World(db), uuid7()
    w.accept(key=key)
    expect(w.accept(key=key, intent=b"other"), (None, "idempotency_conflict"))


@check("a pre-recovery key: retained returns the original, missing creates nothing")
def _():
    w, key = World(db), uuid7()
    db.execute("UPDATE platform_state SET recovery_epoch=%s", (OLD_EPOCH,))
    original = w.accept(key=key, epoch=OLD_EPOCH)
    db.execute("UPDATE platform_state SET recovery_epoch=%s", (EPOCH,))
    expect(w.accept(key=key, epoch=OLD_EPOCH), (original[0], "replayed"))
    before = one(db, "SELECT count(*) FROM operations")
    expect(w.accept(app="lost", epoch=OLD_EPOCH), (None, "recovery_reconciliation_required"))
    expect(one(db, "SELECT count(*) FROM operations"), before)


@check("an old key is refused after its record is gone; other bad keys are invalid")
def _():
    w = World(db)
    expect(w.accept(key=uuid7(8 * 86400))[1], "idempotency_expired")
    expect(w.accept(key=uuid7(-3600))[1], "invalid_request")
    expect(w.accept(key=uuid.uuid4())[1], "invalid_request")


@check("restricted mode pauses new and pending work, and still answers a replay or a withdrawal")
def _():
    w, key = World(db), uuid7()
    original = w.accept(key=key)
    waiting, withdrawn = w.propose(w.accept(app="waiting")[0]), w.propose(w.accept(app="withdrawn")[0])
    jobs = "SELECT count(*) FROM claim_outbox('w', '1 minute')"
    db.execute("UPDATE platform_state SET write_mode='restricted'")
    try:
        expect(w.accept(app="b")[1], "restricted_mode")
        expect((w.start(waiting), one(db, jobs)), ("paused", 0))
        expect(w.accept(key=key), (original[0], "replayed"))
        expect(w.close(withdrawn), "closed")
    finally:
        db.execute("UPDATE platform_state SET write_mode='open'")
    expect((w.start(waiting), one(db, jobs)), ("started", 1))


@check("the merge service can stop new work, and only the operator can open it again")
def _():
    with acting_as("merge_service"):
        expect([one(db, "SELECT restrict_writes('outside_change')") for _ in range(2)], [True, False])
        refused(lambda: db.execute("UPDATE platform_state SET write_mode='open'"), errors.InsufficientPrivilege)
    expect(one(db, "SELECT write_mode, mode_reason FROM platform_state"), ("restricted", "outside_change"))
    with acting_as("observer"):
        refused(lambda: one(db, "SELECT restrict_writes('x')"), errors.InsufficientPrivilege)
    with acting_as("operator"):
        db.execute("UPDATE platform_state SET write_mode='open', mode_reason=NULL")
    expect(World(db).accept()[1], "created")


@check("a tenant is active only once the first commit of its repository is known")
def _():
    w = World(db)
    activate = "UPDATE tenants SET status='Active', first_commit=%s WHERE id=%s"
    with acting_as("operator"):
        for commit in (None, "main", "a" * 39):
            refused(lambda: db.execute(activate, (commit, w.tenant)))
        db.execute(activate, ("a" * 40, w.tenant))


@check("the database knows which migrations it has, and none can run twice")
def _():
    expect([r[0] for r in db.execute("SELECT version FROM migrations ORDER BY version")], [int(f.name[:4]) for f in MIGRATIONS])
    with psycopg.connect(DSN, autocommit=True) as again:
        refused(lambda: again.execute(MIGRATIONS[0].read_text()), errors.DuplicateSchema)


@check("the accepted request cannot be edited later")
def _():
    op = World(db).accept()[0]
    refused(lambda: db.execute("UPDATE operations SET spec='{\"image\":\"evil\"}' WHERE id=%s", (op,)))


# --- merge claim -----------------------------------------------------------
@check("withdrawal against merge, 300 races: exactly one wins each time")
def _():
    w, wins = World(db), {"merge": 0, "withdrawal": 0}
    for n in range(300):
        op = w.propose(w.accept(app=f"r{n}")[0])
        merge, withdraw = together(2, lambda i, c: w.start(op, conn=c) if i == 0 else w.close(op, conn=c))
        if merge == "started":
            expect((withdraw, w.state(op)), ("merge_started", "Merging"))
            w.move(op, "Merging", "AwaitingApproval")
            wins["merge"] += 1
        else:
            expect((merge, withdraw, w.state(op)), ("not_ready", "closed", "Cancelled"))
            wins["withdrawal"] += 1
        w.close(op)
    assert min(wins.values()) > 0, f"the race never happened both ways: {wins}"
    return f"merge won {wins['merge']}, withdrawal won {wins['withdrawal']}"


@check("one merge at a time per repository, and other tenants are unaffected")
def _():
    w, other = World(db), World(db)
    ops = [w.propose(w.accept(app=f"m{i}")[0]) for i in range(8)]
    outsider = other.propose(other.accept()[0])
    out = together(9, lambda i, c: w.start(ops[i], conn=c) if i < 8 else other.start(outsider, conn=c))
    expect((out[:8].count("started"), out[:8].count("repository_busy"), out[8]), (1, 7, "started"))


@check("a requester cannot approve their own change, even through a direct update")
def _():
    w = World(db)
    op = w.propose(w.accept()[0])
    expect(w.start(op, reviewer=w.dev), "reviewer_not_eligible")
    refused(lambda: db.execute("UPDATE operations SET reviewer=requested_by WHERE id=%s", (op,)))
    refused(lambda: w.move(op, "AwaitingApproval", "Merging", {**FULL, "reviewer": str(w.dev)}))
    refused(lambda: db.execute("UPDATE operations SET state='Merging' WHERE id=%s", (op,)))


@check("a reviewer who is not a maintainer, or a changed head, starts nothing")
def _():
    w = World(db)
    op = w.propose(w.accept()[0])
    outsider = one(db, "INSERT INTO principals (issuer, subject) VALUES ('iss', 'outsider') RETURNING id")
    expect(w.start(op, reviewer=outsider), "reviewer_not_eligible")
    expect(w.start(op, head="h2"), "not_ready")


@check("a lost merge response keeps the claim until main has been read")
def _():
    w = World(db)
    op, waiting = w.propose(w.accept(app="a")[0]), w.propose(w.accept(app="b")[0])
    expect(w.start(op), "started")
    assert w.move(op, "Merging", "ReconciliationRequired", {})
    expect((w.close(op), w.start(waiting)), ("merge_started", "repository_busy"))
    refused(lambda: w.move(op, "ReconciliationRequired", "Cancelled", {}))
    assert w.move(op, "ReconciliationRequired", "Cancelled", {"main_commit": "abc"})
    expect(w.start(waiting), "started")


# --- worker lease ----------------------------------------------------------
@check("the last merge of a repository is known, and an unfinished merge does not count")
def _():
    w = World(db)
    last = "SELECT merge_commit FROM last_merge WHERE tenant_id=%s"

    def merge(app, commit):
        op = w.propose(w.accept(app=app)[0])
        expect(w.start(op), "started")
        if commit:
            assert w.move(op, "Merging", "Approved", {"merge_commit": commit, "merge_tree": "t"})
    expect(one(db, last, w.tenant), None)
    merge("a", "first")
    merge("b", "second")
    merge("c", None)
    expect(one(db, last, w.tenant), "second")


@check("a clock that is set back changes neither the last merge nor an app's latest operation")
def _():
    w = World(db)
    w.finish(w.accept(app="a")[0], "Ready")
    update = w.propose(w.accept(app="a", kind="update", base=w.approved("a"))[0])
    expect(w.start(update), "started")
    assert w.move(update, "Merging", "Approved", {"merge_commit": "second", "merge_tree": "t"})
    db.execute("SET session_replication_role = replica")                  # as if the clock was set back before the update
    db.execute("UPDATE operations SET created_at = created_at - interval '1 minute' WHERE id=%s", (update,))
    db.execute("UPDATE operation_events SET occurred_at = occurred_at - interval '1 minute' WHERE operation_id=%s", (update,))
    db.execute("SET session_replication_role = DEFAULT")
    expect(one(db, "SELECT merge_commit FROM last_merge WHERE tenant_id=%s", w.tenant), "second")
    expect(one(db, "SELECT latest_operation FROM application_status WHERE tenant_id=%s", w.tenant), update)


@check("a worker that returns after its lease expired is fenced")
def _():
    w = World(db)
    w.accept()
    db.execute("UPDATE outbox SET finished_at=now() WHERE finished_at IS NULL AND operation_id NOT IN "
               "(SELECT id FROM operations WHERE tenant_id=%s)", (w.tenant,))
    first = one(db, "SELECT id, claim_version FROM claim_outbox('w1', '100 milliseconds')")
    expect(one(db, "SELECT count(*) FROM claim_outbox('w2', '1 minute')"), 0)
    time.sleep(0.2)
    second = one(db, "SELECT id, claim_version FROM claim_outbox('w2', '1 minute')")
    expect((second[0], second[1]), (first[0], first[1] + 1))
    expect(one(db, "SELECT finish_outbox(%s,%s)", *first), False)
    expect(one(db, "SELECT finish_outbox(%s,%s)", *second), True)


@check("8 workers drain 40 jobs without taking one twice")
def _():
    w = World(db)
    for n in range(40):
        w.accept(app=f"j{n}")

    def drain(_, conn):
        mine = []
        while (job := one(conn, "SELECT id, claim_version FROM claim_outbox('w', '1 minute')")):
            assert one(conn, "SELECT finish_outbox(%s,%s)", *job)
            mine.append(job[0])
        return mine
    taken = [j for jobs in together(8, drain) for j in jobs]
    expect((len(taken), len(set(taken))), (40, 40))


@check("a tenant with many jobs has at most three running, and the job of another tenant is next")
def _():
    busy, other = World(db), World(db)
    [busy.accept(app=f"b{n}") for n in range(10)]
    claim = lambda: one(db, "SELECT o.tenant_id, c.id, c.claim_version FROM claim_outbox('w', '1 minute') c JOIN operations o ON o.id = c.operation_id")
    first = claim()
    other.accept(app="late")
    taken = [claim() for _ in range(4)]
    expect([first[0]] + [t and t[0] for t in taken], [busy.tenant, other.tenant, busy.tenant, busy.tenant, None])
    assert one(db, "SELECT finish_outbox(%s,%s)", *first[1:])
    expect(claim()[0], busy.tenant)
    db.execute("UPDATE outbox SET finished_at = now() WHERE finished_at IS NULL")


@check("two workers that ask at the same moment do not give a tenant a fourth job")
def _():
    busy = World(db)
    claim = lambda conn: one(conn, "SELECT id, claim_version FROM claim_outbox('w', '1 minute')")
    [busy.accept(app=f"c{n}") for n in range(6)]
    running = [claim(db), claim(db)]
    with connect(autocommit=False) as first, connect() as second:
        running.append(claim(first))                         # the third job, and nobody else can see that yet
        answer = []
        asks = threading.Thread(target=lambda: answer.append(claim(second)))
        asks.start()
        while asks.is_alive() and one(db, "SELECT wait_event_type FROM pg_stat_activity WHERE pid = %s", second.info.backend_pid) != "Lock":
            time.sleep(0.01)
        first.commit()
        asks.join()
    expect(answer, [None])
    for n in range(50):                                      # two places are taken, and two workers want the third
        assert one(db, "SELECT finish_outbox(%s,%s)", *running.pop())
        busy.accept(app=f"d{n}")
        got = [job for job in together(2, lambda _, conn: claim(conn)) if job]
        expect(len(got), 1)
        running += got
    db.execute("UPDATE outbox SET finished_at = now() WHERE finished_at IS NULL")


# --- transitions -----------------------------------------------------------
def reach(w, state, app):
    """Walks a new operation to state by the shortest legal route."""
    op = w.accept(app=app)[0]
    routes, queue = {"Accepted": []}, ["Accepted"]
    while queue:
        here = queue.pop(0)
        for frm, to in EDGES:
            if frm == here and to not in routes:
                routes[to] = routes[here] + [(frm, to)]
                queue.append(to)
    for frm, to in routes[state]:
        if to == "AwaitingApproval" and frm == "PreparingChange":
            w.move(op, frm, to, {"proposal_number": 1, "proposal_head": "h1"})
        elif to == "Merging":
            expect(w.start(op), "started")
        else:
            assert w.move(op, frm, to)
    return op


@check("every listed transition works, needs its evidence, and nothing else is possible")
def _():
    states = [r[0] for r in db.execute("SELECT name FROM operation_states")]
    closed = {r[0] for r in db.execute("SELECT name FROM operation_states WHERE phase='closed'")}
    needs = {(f, t): e for f, t, e in db.execute("SELECT from_state, to_state, evidence FROM operation_transitions")}
    done = blocked = 0
    for n, frm in enumerate(s for s in states if s not in closed):
        for m, to in enumerate(states):
            if frm == to:
                continue
            w = World(db)
            op = reach(w, frm, f"s{n}x{m}")
            evidence = {**FULL, "reviewer": str(w.reviewer)}
            if (frm, to) not in needs:
                refused(lambda: w.move(op, frm, to, evidence))
                refused(lambda: db.execute("UPDATE operations SET state=%s WHERE id=%s", (to, op)))
                blocked += 1
                continue
            for key in needs[frm, to]:
                refused(lambda: w.move(op, frm, to, {k: v for k, v in evidence.items() if k != key}))
            assert w.move(op, frm, to, evidence)
            expect(one(db, "SELECT closed_at IS NOT NULL FROM operations WHERE id=%s", op), to in closed)
            done += 1
    expect(done, len(needs))
    return f"{done} allowed, {blocked} refused"


@check("a caller with an outdated view changes nothing")
def _():
    w = World(db)
    op = w.merged(w.accept()[0])
    assert w.move(op, "Approved", "Syncing") and w.move(op, "Syncing", "Progressing")
    expect((w.move(op, "Syncing", "Blocked"), w.state(op)), (False, "Progressing"))


@check("each process makes only its own changes, and none can write the journal directly")
def _():
    processes = ("api", "git_worker", "merge_service", "observer", "operator")
    owners = {(f, t): p for f, t, p in db.execute("SELECT from_state, to_state, done_by FROM operation_transitions")}
    turned_away = 0
    for n, ((frm, to), allowed) in enumerate(owners.items()):
        w = World(db)
        op, evidence = reach(w, frm, f"r{n}"), {**FULL, "reviewer": str(w.reviewer)}
        for process in processes:
            if process not in allowed:
                with acting_as(process):
                    refused(lambda: w.move(op, frm, to, evidence), errors.InsufficientPrivilege)
                turned_away += 1
        process = next(p for p in allowed if p != "api")
        with acting_as(process):
            assert w.move(op, frm, to, evidence)
        expect(one(db, "SELECT recorded_by FROM operation_events WHERE operation_id=%s ORDER BY sequence DESC LIMIT 1", op),
               f"platform_{process}")
    for process in processes:
        with acting_as(process):
            for sql in ("UPDATE operations SET reason='x'", "INSERT INTO operation_events VALUES (NULL)", "DELETE FROM outbox",
                        "UPDATE applications SET approved_release='x'", "UPDATE operation_transitions SET done_by='{api}'"):
                refused(lambda: db.execute(sql), errors.InsufficientPrivilege)
    w = World(db)
    with acting_as("api"):
        op, result = w.accept()
        expect((result, w.close(op)), ("created", "closed"))
    with acting_as("git_worker"):
        assert one(db, "SELECT count(*) FROM claim_outbox('w', '1 minute')") == 1
        refused(lambda: w.accept(app="other"), errors.InsufficientPrivilege)
    return f"{turned_away} attempts refused"


@check("a closed operation is final")
def _():
    w = World(db)
    op = w.accept()[0]
    expect(w.close(op), "closed")
    expect(w.close(op), "operation_closed")
    refused(lambda: db.execute("UPDATE operations SET state='Accepted' WHERE id=%s", (op,)))


@check("every change leaves one audit event, and events cannot be edited")
def _():
    w = World(db)
    op = w.finish(w.accept()[0], "Ready")
    expect(one(db, "SELECT close_after_merge(%s, 'maintainer')", op), False)
    expect(one(db, "SELECT count(*) = max(sequence) AND max(sequence) = (SELECT version FROM operations WHERE id=%s) "
                   "FROM operation_events WHERE operation_id=%s", op, op), True)
    refused(lambda: db.execute("UPDATE operation_events SET actor='x'"), errors.InsufficientPrivilege)
    refused(lambda: db.execute("DELETE FROM operation_events"), errors.InsufficientPrivilege)


@check("the review deadline starts at acceptance and the rollout deadline at merge")
def _():
    w = World(db)
    op = w.accept()[0]
    expect(one(db, "SELECT deadline_at = created_at + interval '72 hours' FROM operations WHERE id=%s", op), True)
    w.merged(op)
    expect(one(db, "SELECT deadline_at BETWEEN now() + interval '14 minutes' AND now() + interval '15 minutes' "
                   "FROM operations WHERE id=%s", op), True)


@check("an operation that waits says why, and only a process that can move it on may explain it")
def _():
    w = World(db)
    op = w.propose(w.accept()[0])
    explain = "SELECT explain_operation(%s, %s, %s, 'merge-service', '{\"seen\": 1}')"
    with acting_as("merge_service"):
        expect([one(db, explain, op, *x) for x in (("AwaitingApproval", "awaiting_review"), ("AwaitingApproval", "awaiting_review"),
                                                   ("AwaitingApproval", "approval_not_independent"), ("Merging", "repository_busy"))],
               [True, False, True, False])                                 # nothing new, and no longer in that state
    with acting_as("git_worker"):
        refused(lambda: one(db, explain, op, "AwaitingApproval", "forge_unavailable"), errors.InsufficientPrivilege)
    with acting_as("api"):
        refused(lambda: one(db, explain, op, "AwaitingApproval", "forge_unavailable"), errors.InsufficientPrivilege)
    expect(one(db, "SELECT state, reason, version FROM operations WHERE id=%s", op), ("AwaitingApproval", "approval_not_independent", 5))
    expect(one(db, "SELECT max(sequence) FROM operation_events WHERE operation_id=%s", op), 5)
    expect(w.start(op), "started")
    expect(one(db, "SELECT reason FROM operations WHERE id=%s", op), None)


@check("what a person says when closing an operation stays in the audit trail")
def _():
    w = World(db)
    last = "SELECT reason, evidence ->> 'comment' FROM operation_events WHERE operation_id=%s ORDER BY sequence DESC LIMIT 1"
    early, late = w.accept(app="early")[0], w.merged(w.accept(app="late")[0])
    with acting_as("api"):
        expect(one(db, "SELECT close_before_merge(%s, 'Cancelled', 'withdrawn', 'dev', '{\"comment\": \"wrong port\"}')", early), "closed")
        expect(one(db, "SELECT close_after_merge(%s, 'maintainer', '{\"comment\": \"too slow\"}')", late), True)
    expect((one(db, last, early), one(db, last, late)), (("withdrawn", "wrong port"), ("closed_by_maintainer", "too slow")))


@check("a reader who follows the audit trail with a cursor never misses an event")
def _():
    # The first transaction gets the lower number and ends last. A reader who has seen the
    # second one in the meantime would go on behind it, and never see the first.
    w, seen, cursor = World(db), [], ("0", 0)

    def read():
        nonlocal cursor
        for *place, op in db.execute("SELECT transaction::text, number, operation_id FROM audit_trail WHERE tenant_id = %s "
                                     "AND (transaction, number) > (%s::xid8, %s) ORDER BY transaction, number", (w.tenant, *cursor)):
            cursor = tuple(place)
            seen.append(op)
        return len(seen)

    slow = connect(autocommit=False)
    first = w.accept(app="slow", conn=slow)[0]
    second = w.accept(app="quick")[0]
    expect((read(), one(db, "SELECT count(*) FROM operation_events WHERE operation_id=%s", second)), (0, 1))
    slow.commit()
    slow.close()
    expect((read(), seen), (2, [first, second]))
    third = w.accept(app="later")[0]
    expect((read(), seen), (3, [first, second, third]))


@check("a write transaction that somebody has forgotten holds the audit trail back, wherever it is, and its age says so")
def _():
    def age():
        with acting_as("observer"):
            return one(db, "SELECT oldest_write_transaction()")

    # In another database of the same server, as a login that has nothing to do with the platform.
    elsewhere = psycopg.connect(psycopg.conninfo.make_conninfo(DSN, dbname="postgres"))
    try:
        w = World(db)
        elsewhere.execute("SELECT 1")                                     # it only reads, so nobody waits for it
        time.sleep(0.2)
        expect(age(), 0)
        elsewhere.execute("CREATE TEMPORARY TABLE forgotten (n int)")
        hidden = w.accept()[0]
        time.sleep(1)
        assert 1 <= age() < 60, age()
        expect(one(db, "SELECT count(*) FROM audit_trail WHERE operation_id = %s", hidden), 0)
        expect(one(db, "SELECT count(*) FROM operation_events WHERE operation_id = %s", hidden), 1)
        with acting_as("api"):
            refused(lambda: one(db, "SELECT oldest_write_transaction()"), errors.InsufficientPrivilege)
    finally:
        elsewhere.close()
    until(lambda: one(db, "SELECT count(*) FROM audit_trail WHERE operation_id = %s", hidden) == 1)
    expect(age(), 0)

    # The limit that the lab's server sets for everybody, here with one second for one session.
    with psycopg.connect(DSN) as forgetful:
        forgetful.execute("SET idle_in_transaction_session_timeout = '1s'")
        forgetful.commit()
        forgetful.execute("CREATE TEMPORARY TABLE forgotten (n int)")
        hidden = w.accept("other")[0]
        expect(one(db, "SELECT count(*) FROM audit_trail WHERE operation_id = %s", hidden), 0)
        until(lambda: one(db, "SELECT count(*) FROM audit_trail WHERE operation_id = %s", hidden) == 1)
        refused(lambda: forgetful.execute("SELECT 1"), errors.IdleInTransactionSessionTimeout, psycopg.OperationalError)
        forgetful.close()


@check("the merge service says when main was changed outside the platform, and nobody else can")
def _():
    w = World(db)
    told = lambda: one(db, "SELECT outside_commit, outside_since FROM tenants WHERE id = %s", w.tenant)
    note = lambda commit: one(db, "SELECT note_outside_change(%s, %s)", w.tenant, commit)
    with acting_as("merge_service"):
        expect([note(None), note("a" * 40), note("a" * 40)], [False, True, False])
        commit, since = told()
        expect((commit, note("b" * 40), told()), ("a" * 40, True, ("b" * 40, since)))       # it is still the same trouble
        expect((note(None), told()), (True, (None, None)))
    for process in ("api", "git_worker", "observer"):
        with acting_as(process):
            refused(lambda: note("c" * 40), errors.InsufficientPrivilege)


# --- what the operator does ------------------------------------------------
def administrator():
    """A person who may use the routes under /v1/admin."""
    who = one(db, "INSERT INTO principals (issuer, subject, name) VALUES ('iss', %s, 'vera') RETURNING id", uuid.uuid4().hex)
    with acting_as("operator"):
        db.execute("INSERT INTO administrators VALUES (%s)", (who,))
    return who


def events(since, kind=None):
    """What operator_events has got since then, as (kind, change, before, after, actor, comment)."""
    return db.execute("SELECT kind, change, before, after, actor, comment FROM operator_events WHERE number > %s AND (kind = %s OR %s::text IS NULL) ORDER BY number",
                      (since, kind, kind)).fetchall()


def last_event():
    return one(db, "SELECT COALESCE(max(number), 0) FROM operator_events")


def mode(wanted, who, comment="because"):
    return one(db, "SELECT set_write_mode(%s, %s, %s)", wanted, who, comment)


@check("an administrator can stop new work and open it again, nobody else can, and both leave a record")
def _():
    w, vera, before = World(db), administrator(), last_event()
    with acting_as("api"):
        for who in (w.dev, w.reviewer, uuid.uuid4()):
            refused(lambda: mode("restricted", who), errors.InsufficientPrivilege)
        expect([mode("restricted", vera, "a new database"), w.accept()[1], mode("restricted", vera, "a new database"), mode("open", vera, "it is there")],
               ["done", "restricted_mode", "done", "done"])
        refused(lambda: mode("recovery", vera), errors.CheckViolation)
        refused(lambda: db.execute("SELECT act_as(%s, 'x')", (vera,)), errors.InsufficientPrivilege)
    expect(events(before), [("platform", "changed", {"write_mode": "open"}, {"write_mode": "restricted", "mode_reason": "a new database"}, str(vera), "a new database"),
                            ("platform", "changed", {"write_mode": "restricted", "mode_reason": "a new database"}, {"write_mode": "open", "mode_reason": "it is there"}, str(vera), "it is there")])
    for process in ("git_worker", "merge_service", "observer", "operator"):
        with acting_as(process):
            refused(lambda: mode("restricted", vera), errors.InsufficientPrivilege)


@check("new work cannot begin while main holds a change from outside or somebody has emergency access, and a restore is not ended this way")
def _():
    w, vera = World(db), administrator()
    give = lambda lasts="1 hour", reason="the merge service is broken": one(db, "SELECT give_emergency_access(%s, %s, %s, %s::interval)", w.tenant, w.reviewer, reason, lasts)
    end = lambda: one(db, "SELECT end_emergency_access(%s)", w.tenant)
    note = lambda commit: one(db, "SELECT note_outside_change(%s, %s)", w.tenant, commit)
    try:
        with acting_as("operator"):
            expect(give(), "not_restricted")
        expect(mode("restricted", vera), "done")
        with acting_as("operator"):
            refused(lambda: give("5 hours"), errors.CheckViolation)
            refused(lambda: give("0"), errors.CheckViolation)
            refused(lambda: give(reason=""), errors.CheckViolation)
            expect([give(), give()], ["given", "given_before"])
        for process in ("api", "git_worker", "merge_service", "observer"):
            with acting_as(process):
                refused(give, errors.InsufficientPrivilege)
                refused(end, errors.InsufficientPrivilege)
        with acting_as("merge_service"):
            assert note("a" * 40)
        expect({(r[0], r[1]) for r in db.execute("SELECT kind, person FROM open_obstacles")}, {("outside_change", None), ("emergency_access", str(w.reviewer))})
        expect(mode("open", vera), "obstacles")
        with acting_as("operator"):
            expect([end(), end()], [True, False])
        expect(mode("open", vera), "obstacles")                                             # main is still not as it should be
        with acting_as("merge_service"):
            assert note(None)
        expect(mode("open", vera), "done")
        db.execute("UPDATE platform_state SET write_mode='recovery'")
        with acting_as("api"):
            expect([mode("open", vera), mode("restricted", vera)], ["recovery"] * 2)
    finally:
        db.execute("UPDATE platform_state SET write_mode='open', mode_reason=NULL")


@check("the platform cannot be opened in the moment in which somebody gets emergency access")
def _():
    vera, outcomes = administrator(), {}
    for n in range(20):
        w = World(db)
        expect(mode("restricted", vera), "done")
        rivals = (lambda c: one(c, "SELECT set_write_mode('open', %s, 'x')", vera), lambda c: one(c, "SELECT give_emergency_access(%s, %s, 'x', '1 hour')", w.tenant, w.dev))
        opened, given = together(2, lambda i, c: rivals[i](c))
        assert (opened, given) in (("done", "not_restricted"), ("obstacles", "given")), (opened, given)
        outcomes[opened] = outcomes.get(opened, 0) + 1
        one(db, "SELECT end_emergency_access(%s)", w.tenant)
    expect(mode("open", vera), "done")
    return ", ".join(f"{k}: {v}" for k, v in sorted(outcomes.items()))


@check("an administrator can ask for a tenant, once, and not in a namespace that belongs to somebody else")
def _():
    vera, name = administrator(), "a" + uuid.uuid4().hex[:12]
    ask = lambda name, pods=10, who=vera: one(db, "SELECT register_tenant(%s, %s, %s, 2000, 4096, %s)", name, f"forge/{uuid.uuid4().hex}", pods, who)
    before = last_event()
    with acting_as("api"):
        expect([ask(name), ask(name), ask(name, 11)], ["created", "same", "different"])
        for reserved in ("default", "argocd", "platform-system", "local-path-storage", "kube-system", "kube-x"):
            refused(lambda: ask(reserved), errors.CheckViolation)
        refused(lambda: ask("b" + name, who=World(db).dev), errors.InsufficientPrivilege)
        refused(lambda: db.execute("INSERT INTO tenants (name, namespace, repository) VALUES ('x', 'x', 'x')"), errors.InsufficientPrivilege)
    expect(one(db, "SELECT status, quota_pods FROM tenants WHERE name = %s", name), ("Provisioning", 10))
    kind, change, _, after, actor, _ = events(before, "tenant")[0]
    expect((kind, change, after["name"], after["quota_pods"], actor), ("tenant", "added", name, 10, str(vera)))


@check("a new quota counts at once, and it is in force only when the cluster has these very numbers")
def _():
    w, vera = World(db), administrator()
    name = one(db, "SELECT name FROM tenants WHERE id = %s", w.tenant)
    now = lambda: one(db, "SELECT quota_pods, quota_cpu_millicores, quota_memory_mebibytes, quota_in_force FROM tenants WHERE id = %s", w.tenant)
    change = lambda pods, who=vera: one(db, "SELECT set_quota(%s, %s, 500, 1024, %s)", name, pods, who)
    reached = lambda pods: one(db, "SELECT quota_reached(%s, %s, 500, 1024)", w.tenant, pods)
    before = last_event()
    with acting_as("api"):
        expect([change(5), now(), change(6), now()], [True, (5, 500, 1024, False), True, (6, 500, 1024, False)])
        expect(one(db, "SELECT set_quota('nobody', 5, 500, 1024, %s)", vera), False)
        refused(lambda: change(7, w.dev), errors.InsufficientPrivilege)
        refused(lambda: change(0), errors.CheckViolation)
        refused(lambda: reached(6), errors.InsufficientPrivilege)
    with acting_as("merge_service"):
        expect([reached(5), now()[3], reached(6), now()[3], reached(6)], [False, False, True, True, False])
        refused(lambda: change(7), errors.InsufficientPrivilege)
    expect([(e[2].get("quota_pods"), e[3].get("quota_pods"), e[4]) for e in events(before, "tenant")],
           [(30, 5, str(vera)), (5, 6, str(vera)), (None, None, "platform_merge_service")])


@check("a revocation counts for new requests as soon as somebody has asked for it, and it is in force when the merge service says so")
def _():
    w, vera, (first, second) = World(db), administrator(), (uuid.uuid4().hex * 2 for _ in range(2))
    ask = lambda digest, who=vera: one(db, "SELECT request_revocation(%s, %s, 'a leak')", digest, who)
    note = lambda *digests: one(db, "SELECT note_revoked(%s)", list(digests))
    known = lambda digest: one(db, "SELECT reason, requested_by, in_force_at IS NOT NULL FROM revoked_images WHERE digest = %s", digest)
    with acting_as("api"):
        expect([ask(first), ask(first), known(first)], [True, False, ("a leak", vera, False)])
        refused(lambda: ask(second, w.reviewer), errors.InsufficientPrivilege)
        refused(lambda: ask("latest"), errors.CheckViolation)
        refused(lambda: note(first), errors.InsufficientPrivilege)
    with acting_as("merge_service"):
        expect([note(first, second), note(first, second)], [2, 0])
        refused(lambda: ask(second), errors.InsufficientPrivilege)
    expect([known(first), known(second)], [("a leak", vera, True), (None, None, True)])
    with acting_as("api"):
        expect(ask(second), False)                                                          # it came from the ledger


@check("every change of a setting, a tenant, a role, an account, an administrator or an image leaves a record, whoever made it, and nobody can edit it")
def _():
    before, w, vera = last_event(), World(db), administrator()
    with acting_as("operator"):
        db.execute("INSERT INTO forge_accounts VALUES (%s, %s)", (random.getrandbits(40), w.dev))
        db.execute("DELETE FROM memberships WHERE tenant_id = %s AND role = 'maintainer' AND principal_id = %s", (w.tenant, w.dev))
        db.execute("UPDATE tenants SET reason = 'x' WHERE id = %s", (w.tenant,))
        db.execute("UPDATE tenants SET reason = 'x' WHERE id = %s", (w.tenant,))           # changes nothing
        db.execute("UPDATE platform_state SET review_window = '73 hours'")
        db.execute("UPDATE platform_state SET review_window = '72 hours'")
        db.execute("DELETE FROM administrators WHERE principal_id = %s", (vera,))
    with acting_as("merge_service"):
        one(db, "SELECT note_outside_change(%s, %s)", w.tenant, "a" * 40)
        one(db, "SELECT note_outside_change(%s, NULL)", w.tenant)
    found = [(kind, change) for kind, change, *_ in events(before)]
    expect(found, [("tenant", "added"), *[("role", "added")] * 3, ("administrator", "added"), ("forge_account", "added"), ("role", "removed"), ("tenant", "changed"),
                   *[("platform", "changed")] * 2, ("administrator", "removed"), *[("tenant", "changed")] * 2])
    outside = [e for e in events(before, "tenant") if e[4] == "platform_merge_service"]
    expect([(e[2], e[3]) for e in outside], [({}, {"outside_commit": "a" * 40}), ({"outside_commit": "a" * 40}, {})])
    w.finish(w.accept()[0], "Ready")                                                        # the ledger's position has moved
    expect(len(events(before)), len(found))
    for process in ("api", "git_worker", "merge_service", "observer", "operator"):
        with acting_as(process):
            for sql in ("UPDATE operator_events SET actor = 'x'", "DELETE FROM operator_events", "TRUNCATE operator_events", "INSERT INTO operator_events (kind) VALUES ('x')"):
                refused(lambda: db.execute(sql), errors.InsufficientPrivilege)
    refused(lambda: db.execute("DELETE FROM operator_events"), errors.InsufficientPrivilege)  # not even the owner, by mistake


# --- lifecycle, rollback and the blocked release ---------------------------
@check("A, B, A gives three release IDs, and rollback accepts only a verified release unchanged")
def _():
    w = World(db)
    a = w.finish(w.accept(fingerprint="v1:a")[0], "Ready")
    b = w.finish(w.accept(kind="update", base=w.approved(), fingerprint="v1:b")[0], "Degraded")
    ra, rb = (one(db, "SELECT release_id FROM operations WHERE id=%s", o) for o in (a, b))
    expect(w.accept(kind="rollback", base=rb, target=rb, fingerprint="v1:b")[1], "rollback_ineligible")
    expect(w.accept(kind="rollback", base=rb, target=ra, fingerprint="v1:changed")[1], "rollback_ineligible")
    expect(w.accept(kind="rollback", base=ra, target=ra, fingerprint="v1:a")[1], "base_revision_conflict")
    expect([r[0] for r in db.execute("SELECT release_id FROM rollback_targets WHERE tenant_id=%s", (w.tenant,))], [ra])
    c = w.finish(w.accept(kind="rollback", base=rb, target=ra, fingerprint="v1:a")[0], "Ready")
    prints = [r for r in db.execute("SELECT release_id, spec_fingerprint FROM operations WHERE id = ANY(%s) "
                                    "ORDER BY created_at", ([a, b, c],))]
    expect(len({p[0] for p in prints}), 3)
    expect([p[1] for p in prints], ["v1:a", "v1:b", "v1:a"])


@check("a blocked release refuses new work until it is closed with evidence, then rollback opens")
def _():
    w = World(db)
    w.finish(w.accept()[0], "Ready")
    good = w.approved()
    op = w.merged(w.accept(kind="update", base=good, fingerprint="v1:b")[0])
    bad = w.approved()
    assert w.move(op, "Approved", "Syncing") and w.move(op, "Syncing", "Blocked", {}, "policy_blocked")
    expect(w.accept(kind="rollback", base=bad, target=good)[1], "app_operation_in_progress")
    expect(w.close(op), "already_merged")
    due = "SELECT deadline_at <= now() FROM operations WHERE id=%s"
    expect(one(db, due, op), False)
    expect(one(db, "SELECT close_after_merge(%s, 'maintainer')", op), True)
    expect(one(db, due, op), True)
    refused(lambda: w.move(op, "Blocked", "Failed", {}))
    assert w.move(op, "Blocked", "Failed", {"argo_result": "SyncFailed", "workload": "previous release serving"})
    expect(w.accept(kind="rollback", base=bad, target=good)[1], "created")


@check("a release with a revoked image is no longer offered for a rollback, and nobody can take a revocation back")
def _():
    w, digests = World(db), [uuid.uuid4().hex * 2 for _ in range(3)]
    for n, digest in enumerate(digests):
        w.finish(w.accept(kind="update" if n else "create", base=w.approved(), image=f"localhost:5001/approved/demo@sha256:{digest}")[0], "Ready")

    def offered():
        rows = db.execute("SELECT spec ->> 'image' FROM rollback_targets WHERE tenant_id = %s", (w.tenant,))
        return {r[0].split(":")[-1] for r in rows}
    expect(offered(), set(digests[:2]))                                   # the last one is in force
    note = lambda *d: one(db, "SELECT note_revoked(%s)", list(d))
    with acting_as("merge_service"):
        expect([note(digests[0], digests[0]), note(digests[0]), note()], [1, 0, 0])
        refused(lambda: note("not a digest"))
        refused(lambda: db.execute("DELETE FROM revoked_images"), errors.InsufficientPrivilege)
    expect(offered(), {digests[1]})
    for process in ("api", "git_worker", "observer", "operator"):
        with acting_as(process):
            refused(lambda: note(digests[1]), errors.InsufficientPrivilege)


@check("a name stays reserved until archive, and the old lifecycle never returns")
def _():
    w = World(db)
    w.finish(w.accept()[0], "Ready")
    old = one(db, "SELECT lifecycle_id FROM applications WHERE tenant_id=%s", w.tenant)
    release = w.approved()
    w.finish(w.accept(kind="decommission", base=release)[0], "Deleted")
    expect(w.accept()[1], "lifecycle_conflict")
    expect(w.accept(kind="update", base=w.approved())[1], "lifecycle_conflict")
    w.finish(w.accept(kind="archive", base=w.approved())[0], "Archived")
    new_op, result = w.accept()
    expect((result, one(db, "SELECT lifecycle_id FROM operations WHERE id=%s", new_op)), ("created", f"lc-{new_op}"))
    refused(lambda: db.execute("UPDATE applications SET lifecycle_state='active' WHERE lifecycle_id=%s", (old,)))
    w.finish(new_op, "Ready")
    expect(w.accept(kind="rollback", base=w.approved(), target=release)[1], "rollback_ineligible")


@check("a decommission that failed part-way can be requested again; archive waits for Deleted")
def _():
    w = World(db)
    w.finish(w.accept()[0], "Ready")
    w.finish(w.accept(kind="decommission", base=w.approved())[0], "Failed")
    expect(w.accept(kind="archive", base=w.approved())[1], "lifecycle_conflict")
    expect(w.accept(kind="decommission", base=w.approved())[1], "created")


@check("the newest observation wins, and an old one counts as Unknown")
def _():
    w = World(db)
    w.accept()
    life = one(db, "SELECT lifecycle_id FROM applications WHERE tenant_id=%s", w.tenant)

    def report(status, age):
        return one(db, "SELECT record_observation(%s,%s,NULL,'rel-1','c1',3,3, now() - %s * interval '1 second')", life, status, age)

    def shown():
        return one(db, "SELECT status, last_known, reason, serving_release FROM application_status WHERE lifecycle_id=%s", life)
    expect(shown(), ("Unknown", None, "observation_stale", None))                          # never observed
    with acting_as("observer"):
        expect((report("Ready", 40), shown()), (True, ("Unknown", "Ready", "observation_stale", None)))
        expect((report("Ready", 20), shown()), (True, ("Ready", None, None, "rel-1")))
        expect((report("Progressing", 25), shown()), (False, ("Ready", None, None, "rel-1")))  # arrived out of order
        expect((report("Unknown", 10), shown()), (True, ("Unknown", "Ready", None, "rel-1")))
        expect((report("Unknown", 5), shown()[1]), (True, "Ready"))
    with acting_as("api"):
        refused(lambda: report("Ready", 0), errors.InsufficientPrivilege)


@check("a merged operation that a restored journal has lost is rebuilt from its ledger record")
def _():
    w, key = World(db), uuid7()
    op = w.merged(w.accept(key=key)[0])
    release = w.approved()
    assert w.move(op, "Approved", "Syncing", {"ledger_commit": "the append"})
    expect(one(db, "SELECT ledger_commit FROM platform_state"), "the append")
    record = record_of(op)
    expect(set(record), MERGE_FIELDS)
    lose(op)
    refused(lambda: rebuild(w, record), errors.ObjectNotInPrerequisiteState)                 # only in recovery mode
    with recovery(), acting_as("operator"):
        expect(rebuild(w, record), "restored")
        assert w.move(op, "ReconciliationRequired", "Approved", {"merge_commit": "x", "merge_tree": "tree"})
        expect(rebuild(w, record), "known")
    expect(w.approved(), release)
    expect(w.accept(key=key), (op, "replayed"))
    expect(w.accept(kind="update", base=release)[1], "app_operation_in_progress")


def record_of(op):
    """The merge record that the merge service writes into the ledger."""
    return one(db, """SELECT jsonb_build_object('operation', id, 'type', type, 'app', app_name, 'lifecycle', lifecycle_id,
        'base_release', base_release, 'requester', requested_by, 'reviewer', reviewer, 'recovery_epoch', recovery_epoch,
        'idempotency_key', idempotency_key, 'intent_hash', encode(intent_hash, 'hex'), 'spec_fingerprint', spec_fingerprint,
        'reviewed_head', proposal_head, 'merge_commit', merge_commit, 'merge_tree', 'tree', 'policy_version', policy_version,
        'image_digests', '[]'::jsonb, 'accepted_at', created_at, 'merged_at', now()) FROM operations WHERE id=%s""", op)


def rebuild(w, record):
    return one(db, "SELECT restore_operation(%s,%s,%s,'recovery-operator')", w.tenant, json.dumps(record), '{"image": "x"}')


def lose(*ops, people=(), alive=None):
    """Deletes what an older copy never had. In that copy, the app of the operation alive still runs."""
    db.execute("SET session_replication_role = replica")
    for op in ops:
        for sql in ("DELETE FROM operation_events WHERE operation_id=%s", "DELETE FROM outbox WHERE operation_id=%s",
                    "DELETE FROM applications WHERE lifecycle_id = 'lc-' || %s", "DELETE FROM operations WHERE id=%s"):
            db.execute(sql, (op,))
    for person in people:
        db.execute("DELETE FROM memberships WHERE principal_id=%s", (person,))
        db.execute("DELETE FROM principals WHERE id=%s", (person,))
    db.execute("UPDATE applications SET lifecycle_state='active' WHERE lifecycle_id = 'lc-' || %s", (alive,))
    db.execute("SET session_replication_role = DEFAULT")


@contextlib.contextmanager
def recovery():
    db.execute("UPDATE platform_state SET write_mode='recovery'")
    try:
        yield
    finally:
        db.execute("UPDATE platform_state SET write_mode='open'")


@check("a merge that a restored journal does not know yet is completed, whatever state the operation is in")
def _():
    ways = {"Accepted": lambda w: w.accept()[0], "AwaitingApproval": lambda w: w.propose(w.accept()[0], head="old")}
    ways["Merging"] = lambda w: (op := ways["AwaitingApproval"](w), w.start(op, head="old"))[0]
    for state, make in ways.items():
        w = World(db)
        op = make(w)
        expect(w.state(op), state)
        record = record_of(op) | {"reviewer": str(w.reviewer), "reviewed_head": "h9", "policy_version": "p9", "merge_commit": "m9"}
        with recovery(), acting_as("operator"):
            expect(rebuild(w, record), "completed")
            assert w.move(op, "ReconciliationRequired", "Approved", {"merge_commit": "m9", "merge_tree": "tree"})
        expect(one(db, "SELECT proposal_head, reviewer, policy_version, merge_commit, merge_claim FROM operations WHERE id=%s", op), ("h9", w.reviewer, "p9", "m9", False))
        steps = [r[0] for r in db.execute("SELECT to_state FROM operation_events WHERE operation_id=%s ORDER BY sequence", (op,))]
        expect(steps[-2:], ["ReconciliationRequired", "Approved"])
    w = World(db)
    op = w.propose(w.accept()[0])
    record = record_of(op) | {"reviewer": str(w.reviewer)}
    w.close(op)
    with recovery():
        expect(rebuild(w, record), "closed")
    return ", ".join(ways)


@check("several lost merges of one app come back one after the other, also across an archive and with a lost person")
def _():
    w = World(db)
    old = w.finish(w.accept()[0], "Ready")
    first = w.finish(w.accept(kind="update", base=w.approved())[0], "Ready")
    second = w.merged(w.accept(kind="update", base=w.approved())[0])
    records, release = [record_of(first), record_of(second)], w.approved()
    lose(first, second)
    replaced = lambda op, by: w.move(op, "Approved", "Superseded", {"ledger_commit": "p", "replaced_by": by}, "outcome_lost")
    with recovery(), acting_as("operator"):
        expect(rebuild(w, records[0]), "restored")
        assert w.move(first, "ReconciliationRequired", "Approved", {"merge_commit": "1", "merge_tree": "t"})
        assert replaced(first, f"rel-{second}")
        expect(rebuild(w, records[1]), "restored")
        assert w.move(second, "ReconciliationRequired", "Approved", {"merge_commit": "2", "merge_tree": "t"})
    expect((w.approved(), w.state(first), w.state(old)), (release, "Superseded", "Ready"))
    expect(one(db, "SELECT ledger_commit FROM platform_state"), "p")

    # The name was archived and given to a new app, and the people of that request came after the copy as well.
    w = World(db)
    old = w.finish(w.accept()[0], "Ready")
    gone = w.finish(w.accept(kind="decommission", base=w.approved())[0], "Deleted")
    away = w.finish(w.accept(kind="archive", base=w.approved())[0], "Archived")
    new = w.merged(w.accept()[0])
    records = [record_of(op) for op in (gone, away, new)]
    lose(gone, away, new, people=[w.reviewer], alive=old)
    with recovery(), acting_as("operator"):
        for op, record, later in zip((gone, away, new), records, (away, new, None)):
            expect(rebuild(w, record), "restored")
            assert w.move(op, "ReconciliationRequired", "Approved", {"merge_commit": "m", "merge_tree": "t"})
            assert later is None or replaced(op, f"rel-{later}")
    expect(w.approved(), f"rel-{new}")
    expect(one(db, "SELECT lifecycle_state FROM applications WHERE lifecycle_id = 'lc-' || %s", old), "archived")
    expect(one(db, "SELECT issuer, subject FROM principals WHERE id=%s", w.reviewer), ("lost", str(w.reviewer)))


@check("a proposal that the restored forge has lost is made again, without its old number")
def _():
    w = World(db)
    op = w.propose(w.accept()[0])
    db.execute("UPDATE outbox SET finished_at=now(), attempts=1 WHERE operation_id=%s", (op,))
    again = lambda: one(db, "SELECT propose_again(%s,'main','recovery-operator')", op)
    refused(again, errors.ObjectNotInPrerequisiteState)
    with recovery(), acting_as("operator"):
        expect((again(), again()), (True, False))
    expect(one(db, "SELECT state, proposal_number, proposal_head FROM operations WHERE id=%s", op), ("PreparingChange", None, None))
    expect(one(db, "SELECT finished_at, next_attempt_at <= now() FROM outbox WHERE operation_id=%s", op), (None, True))
    with acting_as("git_worker"):
        assert w.move(op, "PreparingChange", "AwaitingApproval", {"proposal_number": 2, "proposal_head": "h1"})
        refused(lambda: w.move(op, "AwaitingApproval", "PreparingChange"), errors.InsufficientPrivilege)


@check("a journal that came back from a copy closes itself at the first login, whoever that is")
def _():
    settings = lambda: one(db, "SELECT write_mode, mode_reason, restored_until, timeline = current_timeline() FROM platform_state")
    stranger = "check_" + uuid.uuid4().hex[:12]                                               # may sign in, and nothing else
    db.execute(sql.SQL("CREATE ROLE {} LOGIN PASSWORD {}").format(sql.Identifier(stranger), psycopg.conninfo.conninfo_to_dict(DSN).get("password", "")))
    try:
        before = settings()
        with connect(stranger):
            expect((settings(), before[0], before[3]), (before, "open", True))                # nothing happens at an ordinary login
        w = World(db)
        w.finish(w.accept()[0], "Ready")
        newest = one(db, "SELECT max(occurred_at) FROM operation_events")
        db.execute("UPDATE platform_state SET timeline = timeline - 1")                       # as in a copy of an older server
        with connect(stranger, options="-c default_transaction_read_only=on"):
            expect(settings()[0], "open")                                                     # who can only read gets in, and does no harm
        with connect(stranger) as somebody:
            refused(lambda: somebody.execute("SELECT 1 FROM platform.platform_state"), errors.InsufficientPrivilege)
        mode, why, until, trusted = settings()
        expect((mode, why, trusted), ("recovery", "the journal came back from a copy", True))
        assert until >= newest, f"{until} is before the newest entry, which is from {newest}"
        with acting_as("operator"):                                                           # the way out is a recovery, which keeps that time
            db.execute("SELECT begin_recovery(%s,'0','the disk failed', now())", ("3-" + "c" * 32,))
            one(db, "SELECT current_timeline()")                                              # the default of a new row, which the operator may write
        expect(one(db, "SELECT journal_until FROM recoveries"), until)
        expect(settings()[2], None)
    finally:
        db.execute(f"DROP ROLE {stranger}")
        db.execute("DELETE FROM recoveries")
        db.execute("UPDATE platform_state SET write_mode='open', mode_reason=NULL, restored_until=NULL, recovery_epoch=%s, timeline=current_timeline()", (EPOCH,))


@check("without a recovery, nobody opens a journal that the other stores have left behind")
def _():
    settings = lambda: one(db, "SELECT write_mode, recovery_epoch FROM platform_state")
    distrust = lambda epoch, forge=False: one(db, "SELECT distrust(%s, %s)", epoch, forge)
    third, fourth = "3-" + "c" * 32, "4-" + "d" * 32
    begin = lambda epoch: db.execute("SELECT begin_recovery(%s,'0','the disk failed', now() - interval '5 minutes')", (epoch,))
    finish = lambda: one(db, "SELECT finish_recovery('{\"lost\": []}', now())")
    try:
        expect((distrust(EPOCH), settings()), (False, ("open", EPOCH)))
        expect((distrust(third), distrust(third), settings()), (True, False, ("recovery", EPOCH)))  # the ledger went on without this journal
        db.execute("UPDATE platform_state SET write_mode='open'")
        expect((distrust(EPOCH, forge=True), settings()[0]), (True, "recovery"))
        with acting_as("operator"):
            expect(finish(), False)
            begin(third)
            expect(settings(), ("recovery", third))
            begin(fourth)                                                                     # another store was lost before the first one had ended
            expect(db.execute("SELECT epoch, finished_at IS NULL, report ->> 'replacedBy' FROM recoveries ORDER BY epoch").fetchall(),
                   [(third, False, fourth), (fourth, True, None)])
            expect((finish(), finish(), settings()[0]), (True, False, "restricted"))
        for process in ("api", "merge_service", "observer", "git_worker"):
            with acting_as(process):
                refused(lambda: begin(EPOCH), errors.InsufficientPrivilege)
                refused(finish, errors.InsufficientPrivilege)
                refused(lambda: distrust(EPOCH), errors.InsufficientPrivilege)
    finally:
        db.execute("DELETE FROM recoveries")
        db.execute("UPDATE platform_state SET write_mode='open', mode_reason=NULL, recovery_epoch=%s", (EPOCH,))


@check("a create that never merged frees its name and queues the stray proposal for closing")
def _():
    w = World(db)
    op = w.propose(w.accept()[0])
    expect(w.close(op, "Rejected"), "closed")
    expect(one(db, "SELECT count(*) FROM outbox WHERE operation_id=%s AND kind='close_proposal'", op), 1)
    expect(w.accept()[1], "created")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    admin, name = sys.argv[1], f"schema_test_{os.getpid()}"
    with psycopg.connect(admin, autocommit=True) as root:
        root.execute(f"CREATE DATABASE {name}")
        version = root.info.parameter_status("server_version")
    DSN = psycopg.conninfo.make_conninfo(admin, dbname=name)
    try:
        with psycopg.connect(DSN, autocommit=True) as loader:
            migrate(loader)
        with connect() as db:
            db.execute("INSERT INTO platform_state (recovery_epoch, ledger_commit, write_mode) VALUES (%s,'0','open')",
                       (EPOCH,))
            EDGES = [tuple(r) for r in db.execute("SELECT from_state, to_state FROM operation_transitions "
                                                  "ORDER BY from_state, to_state")]
            for run in CHECKS:
                run()
    finally:
        with psycopg.connect(admin, autocommit=True) as root:
            root.execute(f"DROP DATABASE IF EXISTS {name} WITH (FORCE)")
    print(f"{sum(results)} of {len(results)} checks passed on PostgreSQL {version}")
    sys.exit(0 if all(results) else 1)
