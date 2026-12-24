#!/usr/bin/env python3
"""M0-05: races and an outage of the merge service.

Each race runs 100 times, side by side in four repositories: a merge against a withdrawal,
two merges in one repository by two instances of the service, and a merge while the head
changes. The last one runs once more with calls that go straight to the forge. There the
new head has the same content, so the approval stays valid for the forge, and only its
comparison of the heads can refuse. Every repository moves its timing after each attempt
towards the point where the other side wins, so most attempts happen close to that point.

Then no merge service runs for ten minutes while two approved proposals wait.
"""
import concurrent.futures
import json
import random
import threading
import time

import forge
from forge import RUN, Tenant, must
from journal import MergeService, database
from lib import ROOT, check, main, until

MEMBERS = {"dana": "write", "mona": "write", "omar": "write", "git-worker": "read", "merge-service": "write"}
ROUNDS, REPOSITORIES, OUTAGE_SECONDS = 100, 4, 10 * 60
LAB, chance = {}, random.Random(5)
pool = concurrent.futures.ThreadPoolExecutor(16)


@check("setup: journal, five repositories, and the Go merge service")
def _():
    MergeService.build()
    ids = forge.accounts(*MEMBERS)
    j = LAB["journal"] = database("m005")
    people = {name: j.person(name, ids[name]) for name in ("dana", "mona", "omar")}
    LAB["dana"], LAB["tenants"] = people["dana"], []
    for n in range(REPOSITORIES + 1):
        t = Tenant(f"m005-{RUN}-{n}", MEMBERS, ("mona", "omar"))
        t.id = j.tenant(t, developer=[people["dana"]], maintainer=[people["mona"], people["omar"]])
        LAB["tenants"].append(t)
    LAB["waiting"] = LAB["tenants"].pop()
    return j.name


def service(name, tenants, **options):
    return MergeService(LAB["journal"], ROOT / "lab" / "m0" / "merge-service" / f"{RUN}-{name}",
                        tenants=",".join(t.name for t in tenants), **options)


def prepare(t, app):
    """A new request and its proposal, once the forge is ready to merge it."""
    operation = LAB["journal"].accept(t.id, app, LAB["dana"])
    number, head = LAB["journal"].prepare(t, operation)
    ready(t, number)
    return {"tenant": t, "operation": operation, "number": number, "head": head, "app": app}


def ready(t, number):
    """The forge tests a proposal for conflicts after every change, and refuses to merge until then."""
    until(lambda: t.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.03)


def races(kind, race):
    """Runs the race ROUNDS times, side by side in the repositories, and returns what happened."""
    def in_one(i):
        return [race(LAB["tenants"][i], f"{kind}-{n:03d}") for n in range(i, ROUNDS, REPOSITORIES)]
    rounds = [r for part in list(pool.map(in_one, range(REPOSITORIES))) for r in part]
    assert len(rounds) == ROUNDS
    plain = lambda r: {k: v.name if k == "tenant" else v if isinstance(v, (int, float)) else str(v) for k, v in r.items()}
    forge.save(f"race-{kind}.json", [[plain(x) for x in r] if isinstance(r, list) else plain(r) for r in rounds])
    return rounds


class Edge:
    """Finds the delay at which the two sides of a race win equally often, and stays near it."""

    def __init__(self, start, lowest=0.0):
        self.lowest = lowest
        self.of = {t.name: {"delay": start, "step": 0.1, "last": None} for t in LAB["tenants"]}

    def next(self, t):
        return max(self.lowest, self.of[t.name]["delay"] + chance.uniform(-0.03, 0.03))

    def learn(self, t, later):
        """The same winner twice means that the point is further away. Another winner means that it is close."""
        me = self.of[t.name]
        if me["last"] is not None:
            me["step"] = min(0.4, me["step"] * 1.5) if later == me["last"] else max(0.03, me["step"] / 2)
        me["delay"], me["last"] = max(self.lowest, me["delay"] + (me["step"] if later else -me["step"])), later


def on_main(tenants):
    """head -> merge commit for every merge on main. Fails if anything else is on main."""
    found = {}
    for t in tenants:
        t.fetch()
        for line in t.local.git("log", "--first-parent", "--format=%H %P", "main").splitlines():
            commit, *parents = line.split()
            assert commit == t.first or len(parents) == 2, f"{commit} on main is no merge"
            if parents:
                assert parents[1] not in found, f"{parents[1]} was merged twice"
                found[parents[1]] = commit
    return found


def outcome(operation, *states):
    return until(lambda: (lambda s: s if s in states else None)(LAB["journal"].result(operation)), f"{states}", 60, 0.02)


def close_race(wins):
    assert 10 <= wins <= ROUNDS - 10, f"one side won {wins} times, so the timing was not close enough"


@check(f"{ROUNDS} merges against a withdrawal: exactly one side wins each time")
def _():
    j, edge = LAB["journal"], Edge(0.3)
    running = service("races", LAB["tenants"], interval="50ms").start("service-withdrawal.log")

    def race(t, app):
        r = prepare(t, app)
        r["delay"] = edge.next(t)
        must(t.review("mona", r["number"]))
        time.sleep(r["delay"])
        r["withdrawal"] = j.withdraw(r["operation"])
        r["state"] = outcome(r["operation"], "merged", "Cancelled")
        edge.learn(t, later=r["state"] == "Cancelled")
        return r
    try:
        rounds = races("withdrawal", race)
    finally:
        running.stop()
    merged = on_main(LAB["tenants"])
    for r in rounds:
        withdrawn = r["withdrawal"] == "closed"
        assert withdrawn == (r["state"] == "Cancelled") == (r["head"] not in merged), r
        assert withdrawn or r["withdrawal"] in ("merge_started", "already_merged"), r
        assert withdrawn or j.state(r["operation"])["merge_commit"] == merged[r["head"]], r
    wins = sum(r["state"] == "merged" for r in rounds)
    during = sum(r["withdrawal"] == "merge_started" for r in rounds)
    close_race(wins)
    return f"the merge won {wins}, the withdrawal {ROUNDS - wins}; {during} withdrawals met a running merge"


@check(f"{ROUNDS} pairs of merges in one repository, by two instances of the service: one at a time, each once")
def _():
    j = LAB["journal"]
    both = [service(f"pair-{n}", LAB["tenants"], interval="150ms").start(f"service-pair-{n}.log") for n in (1, 2)]

    def race(t, app):
        pair = [prepare(t, f"{app}-{side}") for side in "ab"]
        for approval in [pool.submit(t.review, who, r["number"]) for r, who in zip(pair, ("mona", "omar"))]:
            must(approval.result())
        for r in pair:
            r["state"] = outcome(r["operation"], "merged")
        return pair
    try:
        rounds = races("pair", race)
    finally:
        for one in both:
            one.stop()
    merged = on_main(LAB["tenants"])
    logs = [one.entries() for one in both]
    for r in sum(rounds, []):
        assert j.state(r["operation"])["merge_commit"] == merged[r["head"]], r
        assert sum(e["msg"] == "merged" and e["operation"] == str(r["operation"]) for log in logs for e in log) == 1, f"{r['app']} was merged twice or never"
    # The numbers of the events tell the order. The time of day does not, because the clock can be set back.
    overlapping = j.one("operator", """
        WITH span AS (SELECT o.tenant_id, o.id, e.number AS claimed,
                             (SELECT min(x.number) FROM platform.operation_events x WHERE x.operation_id = o.id AND x.number > e.number) AS released
                      FROM platform.operations o JOIN platform.operation_events e ON e.operation_id = o.id AND e.to_state = 'Merging')
        SELECT count(*) FROM span a JOIN span b ON a.tenant_id = b.tenant_id AND a.claimed < b.claimed AND b.claimed < a.released""")
    assert overlapping == 0, f"{overlapping} merges started before another one in the same repository had ended"
    alarms = sum("outside" in e["msg"] for log in logs for e in log)
    assert alarms == 0, f"{alarms} false alarms about a change outside the platform"
    lost = {why: sum(e.get("start_merge") == why for log in logs for e in log) for why in ("repository_busy", "not_ready")}
    shares = [sum(e["msg"] == "merged" for e in log) for log in logs]
    assert sum(lost.values()) >= 10 and min(shares) >= 10, f"the two instances hardly met: {lost}, {shares}"
    return f"{2 * ROUNDS} merges, {shares[0]} and {shares[1]} by the two instances, which lost the claim to each other {sum(lost.values())} times"


def replace_head(r, other):
    """The result is a function that pushes another commit to the same proposal."""
    r["other"] = other
    return lambda: r["tenant"].propose(r["other"], f"op-{r['operation']}", "git-worker", "-o", "force-push=true")


@check(f"{ROUNDS} merges through the service while the head changes: only the reviewed head merges")
def _():
    j, edge = LAB["journal"], Edge(0.0, lowest=-1.0)
    running = service("races", LAB["tenants"], interval="50ms").start("service-head.log")

    def race(t, app):
        r = prepare(t, app)
        push, r["delay"] = replace_head(r, t.new_commit(app)), edge.next(t)

        def change():
            time.sleep(max(0, r["delay"]))
            return push().returncode == 0
        changed = pool.submit(change)
        time.sleep(max(0, -r["delay"]))                                   # the merge is quick, so the push may have to start first
        must(t.review("mona", r["number"], commit=r["head"]))             # she looked at the old head, as the web page would say
        r["changed"] = changed.result()

        def settled():
            state = j.result(r["operation"])
            return state if state == "merged" or state == "AwaitingApproval" and t.proposal(r["number"])["state"] == "closed" else None
        r["state"] = until(settled, "a merge, or a closed proposal", 60, 0.03)
        if r["state"] != "merged":
            # The service may be holding the claim right now, although it can no longer merge.
            until(lambda: j.withdraw(r["operation"]) == "closed", "the withdrawal", 30, 0.05)
        edge.learn(t, later=r["state"] != "merged")
        return r
    try:
        rounds = races("head", race)
    finally:
        running.stop()
    merged = on_main(LAB["tenants"])
    for r in rounds:
        assert r["other"] not in merged, f"an unreviewed commit was merged: {r}"
        assert (r["state"] == "merged") == (r["head"] in merged), r
    wins = sum(r["state"] == "merged" for r in rounds)
    late = sum(e["msg"] == "the forge refused the merge" for e in running.entries())
    close_race(wins)
    return f"the reviewed head merged {wins} times, and nothing merged {ROUNDS - wins} times; the forge itself refused {late} calls"


def approved(t, app):
    r = prepare(t, app)
    must(t.review("mona", r["number"]))
    return r


@check("the merge service works, stops, and two approved proposals wait")
def _():
    t = LAB["waiting"]
    one = LAB["stopped"] = service("outage", [t], interval="200ms").start("service-outage.log")
    LAB["before"] = approved(t, "before")
    outcome(LAB["before"]["operation"], "merged")
    one.stop()
    LAB["pair"] = [approved(t, f"during-{n}") for n in (1, 2)]
    left = [line for line in forge.run("ps", "-eo", "args").splitlines() if line.startswith(str(MergeService.binary))]
    assert not left, f"a merge service still runs: {left}"
    LAB["main"], LAB["since"], LAB["looks"], LAB["done"] = t.main(), time.monotonic(), [], threading.Event()

    def watch():
        while not LAB["done"].wait(1):
            LAB["looks"].append(t.main())
    threading.Thread(target=watch, daemon=True).start()


@check(f"{ROUNDS} merge calls straight to the forge while the head changes: it never merges another head")
def _():
    edge = Edge(0.1)

    def race(t, app):
        r = approved(t, app)
        push, start = replace_head(r, t.same_change(r["head"])), threading.Barrier(2)
        r["delay"] = edge.next(t)

        def change():
            start.wait()
            return push().returncode == 0
        changed = pool.submit(change)
        start.wait()
        time.sleep(r["delay"])
        answer = t.merge("merge-service", r["number"], r["head"])
        r["changed"], r["status"], r["message"] = changed.result(), answer.status, answer.message
        if not answer.ok:
            # It may have refused only because it was still testing the new head. Then ask until it has decided.
            assert r["changed"], r
            again = until(lambda: (lambda a: None if a.message.startswith("Please try again later") else a)(
                t.merge("merge-service", r["number"], r["head"])), "a decision of the forge", 60, 0.05)
            r["again"] = f"{again.status} {again.message}"
        assert LAB["journal"].withdraw(r["operation"]) == "closed"        # the journal took no part in this race
        edge.learn(t, later=answer.ok)                                    # a later call lets the new head win more often
        return r
    rounds = races("direct", race)
    merged = on_main(LAB["tenants"])
    for r in rounds:
        assert r["other"] not in merged, f"the forge merged another head: {r}"
        assert (r["status"] == 200) == (r["head"] in merged), r
        assert r["status"] == 200 or r["again"] == "409 head out of date", r
    wins = sum(r["status"] == 200 for r in rounds)
    first = sorted({f"{r['status']} {r['message']}" for r in rounds if r["status"] != 200})
    close_race(wins)
    return f"{wins} merged the head that was sent; {ROUNDS - wins} were refused with {json.dumps(first)}, and all of them again with head out of date"


@check("nothing merges during ten minutes without a merge service, and both proposals merge afterwards")
def _():
    j, t, one = LAB["journal"], LAB["waiting"], LAB["stopped"]
    time.sleep(max(0, LAB["since"] + OUTAGE_SECONDS - time.monotonic()))
    LAB["done"].set()
    waited = time.monotonic() - LAB["since"]
    assert set(LAB["looks"]) == {LAB["main"]}, "main changed without the service"
    assert all(j.state(r["operation"])["state"] == "AwaitingApproval" for r in LAB["pair"])
    started = time.monotonic()
    one.start("service-outage.log")
    try:
        for r in LAB["pair"]:
            outcome(r["operation"], "merged")
        took = time.monotonic() - started
    finally:
        one.stop()
    merged = on_main([t])
    assert set(merged) == {r["head"] for r in [LAB["before"], *LAB["pair"]]}, merged
    return f"main unchanged in {len(LAB['looks'])} looks over {waited:.0f} s, and both merged {took:.1f} s after the service started"


if __name__ == "__main__":
    main()
