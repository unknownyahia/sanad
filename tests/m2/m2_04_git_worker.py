#!/usr/bin/env python3
"""Package 2.4: the Git worker with the lab's forge, killed and delayed at every step.

    tests/m2/m2_04_git_worker.py            # needs `make services`, about ten minutes

cut.py explains how the worker is interrupted at an exact message. After each kill, the
test ends the worker's lease by hand, because it would otherwise wait a minute every time.
One case waits for a real lease to end.
"""
import contextlib
import itertools
import pathlib
import re
import shutil
import tempfile
import time

import lab                                      # first: it makes the helpers of M0 importable
import cut as cuts
from lab import forge, git_worker, journals, until
from lib import check, evidence, main

places = []


def names_operation(commit):
    found = re.search(r"^Operation: (\S+)$", alpha.local.git("log", "-1", "--format=%B", commit), flags=re.M)
    return found and found[1]


def proposals(operation):
    """The proposals in the forge whose commit names this operation, as (number, state, head)."""
    found = alpha.proposals()
    alpha.local.git("fetch", "-q", alpha.url(forge.OPERATOR), "+refs/pull/*/head:refs/proposals/*")
    return [(p["number"], p["state"], p["head"]["sha"]) for p in found if names_operation(p["head"]["sha"]) == operation]


def jobs(operation, kind):
    return journal.sql("operator", "SELECT finished_at IS NOT NULL, attempts, finished_at < next_attempt_at FROM platform.outbox WHERE operation_id = %s AND kind = %s", operation, kind)


def done(operation, kind="propose"):
    found = jobs(operation, kind)
    return bool(found) and found[0][0]


def time_passes():
    """Ends every lease and every delay, as if a minute had gone by."""
    with lab.owner(journal) as db:
        db.execute("UPDATE platform.outbox SET lease_expires_at = now() - interval '1 second', next_attempt_at = now() WHERE finished_at IS NULL")


def request(app, kind="create", base=None, image="1"):
    return str(journal.accept(tenant, app, dana, kind, base, image * 64))


def prepared(operation):
    """The one proposal is there, it is the commit that the reference builds, and the journal knows its number."""
    state, found = journal.state(operation), proposals(operation)
    assert state["state"] == "AwaitingApproval" and state["reason"] == "awaiting_review", state
    assert len(found) == 1, f"{len(found)} proposals: {found}"
    number, status, head = found[0]
    assert (number, status, head) == (state["number"], "open", state["head"]), (found, state)
    assert head == journal.proposal_commit(alpha, operation), "the reference builds another commit"
    return state


@check("a request becomes one proposal: the commit that the reference builds, and its number in the journal")
def _():
    global journal, alpha, tenant, dana, mona, worker, line
    lab.build("git-worker")
    people = forge.accounts("dana", "mona", "git-worker", "merge-service")
    alpha = forge.Tenant(f"gw-{forge.RUN}", {"dana": "write", "mona": "write", "git-worker": "write", "merge-service": "admin"})
    journal = journals.database("m2_04")
    dana, mona = journal.person("dana", people["dana"]), journal.person("mona", people["mona"])
    tenant = journal.tenant(alpha, developer=[dana], maintainer=[mona])
    line = cuts.Cut(database=("127.0.0.1", 5432), forge=("127.0.0.1", 3000))
    worker = git_worker(journal, ROOT / "direct").start()
    operation = request("first")
    until(lambda: done(operation), "the job to be finished", 30, 0.1)
    state = prepared(operation)
    worker.stop()
    return f"proposal {state['number']}"


@contextlib.contextmanager
def another_worker(_):
    time_passes()
    other = git_worker(journal, ROOT / "direct").start()
    try:
        yield
    finally:
        other.stop()


def every_step(what, begin, finished, right, act="kill"):
    numbers = itertools.count(1)

    def fresh():
        shutil.rmtree(ROOT / "cut", ignore_errors=True)             # so that every run needs the same steps
        return begin(next(numbers))
    line.chance.clear()
    hit = cuts.every_step(line, git_worker(journal, ROOT / "cut", "-cut", line.address("database"), line.address("forge")),
                          fresh, finished, right, another_worker, act)
    places.extend(f"{what}, {act} at {times}. {message}" for message, times in hit)
    places.extend(f"{what}, came only by chance and never again: {times}. {message}" for message, times in line.chance)
    return f"{len(hit)} steps, and {len(line.chance)} repetitions that never came again"


@check("the worker is killed at every step of a proposal: one proposal exists, and the journal has its number")
def _():
    result = every_step("propose", lambda at: request(f"kill-{at}"), done, prepared)
    assert any("POST git-receive-pack" in place for place in places), "the push itself was not among the steps"
    return result


@check("the worker is delayed at every step until another one has done the job: still one open proposal")
def _():
    return every_step("propose", lambda at: request(f"late-{at}"), done, prepared, "freeze")


def withdrawn(at):
    operation = request(f"away-{at}")
    helper = git_worker(journal, ROOT / "direct").start()
    until(lambda: done(operation), "the proposal", 30, 0.05)
    helper.stop()
    assert journal.withdraw(operation, str(dana)) == "closed"
    return operation


def closed(operation):
    state, found = journal.state(operation), proposals(operation)
    assert state["state"] == "Cancelled" and [p[1] for p in found] == ["closed"], (state, found)


@check("the worker is killed at every step of closing a proposal: it is closed in the end")
def _():
    return every_step("close", withdrawn, lambda op: done(op, "close_proposal"), closed)


@check("a request that is withdrawn before its proposal exists never gets one")
def _():
    operation = request("gone")
    assert journal.withdraw(operation, str(dana)) == "closed"
    worker.start()
    until(lambda: done(operation, "close_proposal"), "the job to be finished", 30, 0.1)
    time.sleep(1)
    worker.stop()
    assert not proposals(operation), proposals(operation)


@check("while the forge is away, the operation says so, and the worker goes on by itself afterwards")
def _():
    line.away.add("forge")
    behind = git_worker(journal, ROOT / "cut", "-cut", line.address("database"), line.address("forge"))
    operation = request("waits")
    line.start(behind)
    until(lambda: journal.state(operation)["reason"] == "forge_unavailable", "the reason", 30, 0.1)
    before = journal.state(operation)["state"]
    line.away.clear()
    started = time.monotonic()
    until(lambda: done(operation), "the worker to try again", 60, 0.1)
    behind.stop()
    prepared(operation)
    return f"state {before}, and the proposal {time.monotonic() - started:.0f} s after the forge was back"


@check("40 requests at once: at most five pushes run at the same moment, and each request has its proposal")
def _():
    behind = git_worker(journal, ROOT / "cut", "-cut", line.address("database"), line.address("forge"))
    line.most_pushes = 0
    all_of_them = [request(f"many-{i}") for i in range(40)]
    line.start(behind)
    started = time.monotonic()
    until(lambda: all(done(op) for op in all_of_them), "all jobs", 300, 0.2)
    took = time.monotonic() - started
    behind.stop()
    heads = {p["head"]["sha"]: p["number"] for p in alpha.proposals("open")}
    for operation in all_of_them:
        state = journal.state(operation)
        assert state["state"] == "AwaitingApproval" and heads[state["head"]] == state["number"], state
    assert 1 < line.most_pushes <= 5, f"{line.most_pushes} pushes at the same moment"
    return f"{line.most_pushes} at most, all done after {took:.0f} s"


@check("a change starts from the merge of its base release, also on a new clone and after main has moved")
def _():
    service = journals.MergeService(journal, evidence("merge-service"), tenants=alpha.name)
    service.build()
    first = [request(f"base-{i}") for i in range(2)]
    worker.start()
    until(lambda: all(done(op) for op in first), "the proposals", 30, 0.1)
    for operation in first:
        forge.must(alpha.review("mona", journal.state(operation)["number"]))
    until(lambda: service.once() and all(journal.result(op) == "merged" for op in first), "both merges", 60)
    with lab.owner(journal) as db:                      # the parts behind the merge do not exist here
        db.execute("ALTER TABLE platform.operations DISABLE TRIGGER USER")
        db.execute("UPDATE platform.operations SET state = 'Ready', closed_at = now() WHERE merge_commit IS NOT NULL")
        db.execute("ALTER TABLE platform.operations ENABLE TRIGGER USER")
    worker.stop()
    fresh = git_worker(journal, ROOT / "fresh").start()
    operation = request("base-0", "update", f"rel-{first[0]}", "2")
    until(lambda: done(operation), "the proposal", 30, 0.1)
    fresh.stop()
    state = journal.state(operation)
    parent = alpha.local.git("rev-parse", state["head"] + "^") if proposals(operation) else None
    assert parent == journal.state(first[0])["merge_commit"] != alpha.main(), (parent, alpha.main())
    prepared_again = journal.proposal_commit(alpha, operation)
    assert prepared_again == state["head"], "the reference builds another commit"


@check("the worker's own lease ends after a real crash, and nobody has to help")
def _():
    behind = git_worker(journal, ROOT / "cut", "-cut", line.address("database"), line.address("forge"))
    operation = request("alone")
    line.start(behind, ("from the forge: the answer to POST git-receive-pack", 1))
    until(line.acted.is_set, "the crash", 30, 0.02)
    crashed = time.monotonic()
    behind.start()
    until(lambda: done(operation), "the lease to end", 90, 0.5)
    behind.stop()
    prepared(operation)
    return f"{time.monotonic() - crashed:.0f} s after the crash, which came right after the push"


@check("the worker's log holds no token, and says for every job how it ended")
def _():
    text = evidence("git-worker.log").read_text() + evidence("git-worker-cut.log").read_text()
    assert forge.key("git-worker.token") not in text and "Basic " not in text, "a login is in the log"
    evidence("steps.txt").write_text("\n".join(places) + "\n")
    assert "panic" not in text and "goroutine" not in text
    return f"{text.count('finished a job')} jobs finished, {text.count('will try again')} tried again"


if __name__ == "__main__":
    ROOT = pathlib.Path(tempfile.mkdtemp(prefix="sanad-m2-04-"))
    main()
