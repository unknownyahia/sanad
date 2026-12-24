#!/usr/bin/env python3
"""M0-06: late and repeated calls.

1. Repeats every call that a process might send twice: the same proposal while it is open,
   after it was closed and after it was merged, and the same merge.
2. Cuts the connection during 50 merge calls while the forge is busy, and measures how
   long afterwards the merge still reaches main. The merge timeout follows from that.
3. Does the same on a forge with a single processor, to see what a slow forge changes.
4. Lets the Go merge service work through a line that breaks during merge calls, while it
   is killed again and again, and with a forge that stands still during a merge.
"""
import collections
import concurrent.futures
import json
import math
import random
import re
import socket
import statistics
import struct
import threading
import time
import uuid

import forge
from forge import RUN, Tenant, api, key, must
from journal import MergeService, database
from lib import ROOT, check, main, run, until

MEMBERS = {"dana": "write", "mona": "write", "git-worker": "read", "merge-service": "write"}
CUTS, LINES = 50, 5
LAB, chance = {}, random.Random(6)
pool = concurrent.futures.ThreadPoolExecutor(24)


def tenant(name):
    t, who = Tenant(f"m006-{RUN}-{name}", MEMBERS), LAB["people"]
    t.id = LAB["journal"].tenant(t, developer=[who["dana"]], maintainer=[who["mona"]])
    return t


def service(name, *tenants, **options):
    return MergeService(LAB["journal"], ROOT / "lab" / "m0" / "merge-service" / f"{RUN}-{name}", tenants=",".join(t.name for t in tenants), **options)


def request(t, app):
    return LAB["journal"].accept(t.id, app, LAB["people"]["dana"])


def approved(t, app):
    """A request with an approved proposal that the forge is ready to merge."""
    operation = request(t, app)
    number, head = LAB["journal"].prepare(t, operation)
    until(lambda: t.proposal(number)["mergeable"], "the forge to call it mergeable", 90, 0.03)
    must(t.review("mona", number))
    return {"operation": operation, "number": number, "head": head, "app": app}


def merges(t):
    """head -> merge commit for every merge on main. Fails if a head is there twice."""
    t.fetch()
    found = {}
    for line in t.local.git("log", "--first-parent", "--format=%H %P", "main").splitlines():
        commit, *parents = line.split()
        assert commit == t.first or len(parents) == 2, f"{commit} on main is no merge"
        if parents:
            assert parents[1] not in found, f"{parents[1]} was merged twice"
            found[parents[1]] = commit
    return found


@check("setup: journal, accounts, and the Go merge service")
def _():
    MergeService.build()
    ids = forge.accounts(*MEMBERS)
    j = LAB["journal"] = database("m006")
    LAB["people"] = {name: j.person(name, ids[name]) for name in ("dana", "mona")}
    for name, fn in REPEATED.items():
        LAB[name] = pool.submit(fn)
    return j.name


# --- repeated calls ----------------------------------------------------------
REPEATED = {}


def repeated(name):
    """These cases have a repository each and run side by side."""
    def wrap(fn):
        REPEATED[name] = fn
        check(name)(lambda: LAB[name].result())
        return fn
    return wrap


def pushed(out):
    """The number of the proposal, or the forge's reason for refusing the push."""
    if out.returncode == 0:
        return int(re.search(r"/pulls/(\d+)", out.stderr)[1])
    return re.search(r"\((.+?)\)\s*$|remote rejected\].*?\((.*)\)", out.stderr, flags=re.M | re.S)[0].strip(" ()\n")


@repeated("the same proposal again while it is open, and after it was closed")
def _():
    j, t = LAB["journal"], tenant("closed")
    operation = request(t, "web")
    number, head = j.prepare(t, operation)
    topic, before = f"op-{operation}", t.main()
    again = pushed(t.propose(head, topic))
    assert "same as the old commit" in str(again) and len(t.proposals()) == 1, again
    assert j.withdraw(operation) == "closed"
    one = service("closed", t)
    one.once()
    assert t.proposal(number)["state"] == "closed"
    late = pushed(t.propose(head, topic))                                  # the Git worker's call arrives once more
    assert late != number and t.proposal(late)["state"] == "open", late
    by_topic = must(api("merge-service", "GET", f"/repos/{t.repo}/pulls/main/git-worker/{topic}")).json["number"]
    log = [e for e in one.once() if e["msg"] == "closed a stray proposal"]
    assert [(e["proposal"], e["names_operation"]) for e in log] == [(late, str(operation))], log
    assert [p["state"] for p in t.proposals()] == ["closed", "closed"] and t.main() == before
    print(f"      while it was open: {again}\n      after it was closed: proposal {late} with the same topic. The forge's search by topic returns only number {by_topic}.")
    return "the late one was a stray, and the merge service closed it"


@repeated("the same proposal and the same merge again after it was merged")
def _():
    j, t = LAB["journal"], tenant("merged")
    r = approved(t, "web")
    service("merged", t).once()
    assert j.result(r["operation"]) == "merged"
    merged = t.main()
    again = pushed(t.propose(r["head"], f"op-{r['operation']}"))
    assert "already contains this commit" in str(again) and len(t.proposals()) == 1, again
    answer = t.merge("merge-service", r["number"], r["head"])
    assert not answer.ok and t.main() == merged, answer
    print(f"      the proposal: {again}\n      the merge: {answer.status} {answer.message}")
    return "both refused"


@repeated("proposals that no process recorded are closed, however they were made")
def _():
    j, t = LAB["journal"], tenant("strays")
    before, one = t.main(), service("strays", t)
    open_operation = request(t, "web")
    number, head = j.prepare(t, open_operation)
    preparing = request(t, "later")
    assert j.one("git_worker", "SELECT platform.move_operation(%s, 'Accepted', 'PreparingChange', NULL, 'git-worker')", preparing)
    real = j.proposal_commit(t, preparing)

    def forged(names):
        return t.new_commit("x", message=f"create x: rel-{names}\n\nOperation: {names}\n")
    t.push("dana", f"{t.new_commit('side')}:refs/heads/side")
    strays = {
        "the recorded commit, pushed by somebody else": pushed(t.propose(head, f"op-{open_operation}", "dana")),
        "another commit that names a recorded operation": pushed(t.propose(forged(open_operation), "op-1", "dana")),
        "an operation that does not exist": pushed(t.propose(forged(uuid.uuid4()), "op-2", "dana")),
        "a branch, as people normally do it": must(api("dana", "POST", f"/repos/{t.repo}/pulls", {"head": "side", "base": "main", "title": "side"})).json["number"]}
    waits = pushed(t.propose(forged(preparing), "op-3", "dana"))
    state = lambda: {p["number"] for p in t.proposals("open")}
    one.once()
    assert state() == {number, waits}, (state(), strays)
    recorded = pushed(t.propose(real, f"op-{preparing}"))
    j.sql("git_worker", "SELECT platform.move_operation(%s, 'PreparingChange', 'AwaitingApproval', NULL, 'git-worker', %s)",
          preparing, json.dumps({"proposal_number": recorded, "proposal_head": real}))
    one.once()
    assert state() == {number, recorded} and t.main() == before, state()
    return f"{len(strays)} at once, and one that named an operation in preparation as soon as the real proposal was recorded"


@repeated("the Git worker finds its proposal again after it crashed before recording it")
def _():
    j, t = LAB["journal"], tenant("crash")
    operation = request(t, "web")
    assert j.one("git_worker", "SELECT platform.move_operation(%s, 'Accepted', 'PreparingChange', NULL, 'git-worker')", operation)
    first = pushed(t.propose(j.proposal_commit(t, operation), f"op-{operation}"))          # and now it crashes
    service("crash", t).once()
    commit = j.proposal_commit(t, operation)                                               # the retry
    found = [p["number"] for p in t.proposals("open", "git-worker") if p["head"]["sha"] == commit]
    assert found == [first], found
    j.sql("git_worker", "SELECT platform.move_operation(%s, 'PreparingChange', 'AwaitingApproval', NULL, 'git-worker', %s)",
          operation, json.dumps({"proposal_number": first, "proposal_head": commit}))
    must(t.review("mona", first))
    until(lambda: service("crash", t).once() and j.result(operation) == "merged", "the merge", 30, 0.2)
    return "by its commit, which every retry builds with the same ID"


# --- cut calls ---------------------------------------------------------------
class Watch:
    """Notes when main of a repository changes, about every 20 ms."""

    def __init__(self, t):
        self.t, self.seen, self.slowest, self.on = t, [], 0.0, True
        self.thread = threading.Thread(target=self.run, daemon=True)
        self.thread.start()

    def run(self):
        last = self.t.first
        while self.on:
            started = time.monotonic()
            answer = api("merge-service", "GET", f"/repos/{self.t.repo}/branches/main")
            now = time.monotonic()
            self.slowest = max(self.slowest, now - started)
            if answer.ok and answer.json["commit"]["id"] != last:
                last = answer.json["commit"]["id"]
                self.seen.append({"at": now, "commit": last, "title": answer.json["commit"]["message"].splitlines()[0]})
            time.sleep(0.015)

    def merged(self, number):
        return next((s for s in self.seen if s["title"] == f"Merge proposal {number}"), None)

    def stop(self):
        self.on = False
        self.thread.join()


class Busy:
    """Three people who push proposals, and one who reads lists, in repositories of their own."""

    def __init__(self, name):
        self.on, self.calls, self.fetches = True, collections.Counter(), []
        jobs = [(self.push, Tenant(f"m006-{RUN}-{name}-{n}", MEMBERS)) for n in range(3)]
        jobs += [(self.read, jobs[0][1]), (self.fetch, jobs[1][1])]
        self.threads = [threading.Thread(target=fn, args=(t,), daemon=True) for fn, t in jobs]
        for thread in self.threads:
            thread.start()

    def push(self, t):
        while self.on:
            number, _ = t.open_proposal(f"load-{uuid.uuid4().hex[:8]}")
            api("dana", "PATCH", f"/repos/{t.repo}/pulls/{number}", {"state": "closed"})
            self.calls["pushes"] += 1

    def read(self, t):
        while self.on:
            t.proposals("all", "mona")
            self.calls["lists"] += 1

    def fetch(self, t):
        """What the merge service does in every look. Its timeout relies on how long this takes."""
        while self.on:
            started = time.monotonic()
            t.fetch()
            self.fetches.append(time.monotonic() - started)
            time.sleep(0.1)

    def stop(self):
        self.on = False
        for thread in self.threads:
            thread.join()


def cut_merge(t, number, head, after, hard):
    """Sends a merge call and cuts the line. Returns the moment of the cut, or None if the answer came first."""
    body = json.dumps({"Do": "merge", "MergeTitleField": f"Merge proposal {number}", "head_commit_id": head})
    line = socket.create_connection(("127.0.0.1", 3000))
    line.sendall((f"POST /api/v1/repos/{t.repo}/pulls/{number}/merge HTTP/1.1\r\nHost: {forge.HOST}\r\nAuthorization: token {key('merge-service.token')}\r\n"
                  f"Content-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n{body}").encode())
    line.settimeout(max(after, 0.001))
    try:
        line.recv(1)
        return None
    except TimeoutError:
        return time.monotonic()
    finally:
        if hard:
            line.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))      # a reset instead of a goodbye
        line.close()


def ready(t, app):
    number, head = t.open_proposal(app)
    must(t.review("mona", number))
    until(lambda: t.proposal(number)["mergeable"], "the forge to call it mergeable", 90, 0.03)
    return number, head


def cut_calls(name, count, patience):
    """Cuts merge calls in several repositories at once. Returns one entry for each cut call."""
    repositories = [Tenant(f"m006-{RUN}-{name}-{n}", MEMBERS) for n in range(LINES)]
    watches, busy = [Watch(t) for t in repositories], Busy(f"{name}-load")

    def whole(t):
        number, head = ready(t, "whole")
        started = time.monotonic()
        must(t.merge("merge-service", number, head))
        return time.monotonic() - started

    def in_one(i):
        t, watch, out = repositories[i], watches[i], []
        while len(out) < count // LINES:
            number, head = ready(t, f"cut-{uuid.uuid4().hex[:8]}")
            after, hard = chance.uniform(0, 1.1 * usual), chance.random() < 0.5
            cut = cut_merge(t, number, head, after, hard)
            if cut is None:
                continue                                                  # answered before the cut, so this one does not count
            until(lambda: watch.merged(number) or time.monotonic() > cut + patience, "main", patience + 60, 0.02)
            out.append({"repository": t.name, "number": number, "head": head, "cut_after": after, "reset": hard, "cut": cut})
        return out
    try:
        usual = statistics.median(pool.map(whole, repositories))
        calls = [c for part in pool.map(in_one, range(LINES)) for c in part]
        processor = run("docker", "stats", "--no-stream", "--format", "{{.CPUPerc}}", "sanad-forge")
    finally:
        busy.stop()
    print(f"      a whole merge call took {usual:.2f} s. Meanwhile: {dict(busy.calls)}, {len(busy.fetches)} fetches of "
          f"{statistics.median(busy.fetches):.2f} s, at most {max(busy.fetches):.2f} s; forge at {processor} processor", flush=True)
    return {"calls": calls, "repositories": repositories, "watches": watches, "usual": usual, "slowest_fetch": max(busy.fetches), "patience": patience}


def judge(name, phase):
    """Runs a while after the last cut. Adds what became of each call, and repeats the call."""
    for watch in phase["watches"]:
        watch.stop()
    on_main = {t.name: merges(t) for t in phase["repositories"]}
    by_name = {t.name: (t, w) for t, w in zip(phase["repositories"], phase["watches"])}

    def one(c):
        t, watch = by_name[c["repository"]]
        seen, shown = watch.merged(c["number"]), t.proposal(c["number"])
        c["reached_main"], c["called_merged"] = c["head"] in on_main[t.name], shown["merged"]
        assert c["reached_main"] == bool(seen), c
        c["late_by"] = seen["at"] - c.pop("cut") if seen else c.pop("cut") and None
        return c
    calls = list(map(one, phase["calls"]))
    # The same call once more. It must not change main if the first one has worked.
    for c in calls:
        t = by_name[c["repository"]][0]
        if c["reached_main"]:
            before, again = t.main(), t.merge("merge-service", c["number"], c["head"])
            c["repeated"] = f"{again.status} {again.message}"
            assert t.main() == before, f"a repeated call changed main: {c}"
    forge.save(f"cut-calls-{name}.json", calls)
    return calls


def summary(calls, phase):
    late = [max(0.0, c["late_by"]) for c in calls if c["late_by"] is not None]
    odd = sum(c["reached_main"] != c["called_merged"] for c in calls)
    assert late, "no merge reached main after a cut, so nothing was measured"
    return max(late), (f"{len(calls)} cut calls: {len(late)} merges still reached main, {statistics.median(late):.2f} s after the cut on average and "
                       f"{max(late):.2f} s at most; {len(calls) - len(late)} never did; {odd} of them left main and the proposal in disagreement")


@check(f"{CUTS} merge calls are cut while the forge is busy")
def _():
    LAB["normal"] = cut_calls("busy", CUTS, 6)
    LAB["normal"]["ended"] = time.monotonic()
    LAB["chaos"] = pool.submit(chaos)                                     # uses the minute in which late merges may still come
    return f"{len(LAB['normal']['calls'])} calls in {LINES} repositories"


@check("the longest delay is known, and the merge timeout follows from it")
def _():
    phase = LAB["normal"]
    time.sleep(max(0, phase["ended"] + 60 - time.monotonic()))     # nothing may appear later than what was measured
    longest, text = summary(judge("busy", phase), phase)
    timeout = max(60, math.ceil(2 * longest))
    forge.save("merge-timeout.json", {"longest_delay_s": round(longest, 3), "merge_timeout_s": timeout})
    print(f"      {text}")
    assert timeout == 60, f"the service's default of 60 s is too short: {timeout} s"
    return f"longest delay {longest:.2f} s, so the merge timeout is {timeout} s"


# --- the merge service under bad conditions -----------------------------------
class Line:
    """A line to the forge that notes when a merge call is answered, and breaks during a share of them."""

    def __init__(self, share=0.0):
        self.share, self.cuts, self.answered, self.server = share, 0, threading.Event(), socket.create_server(("127.0.0.1", 0))
        self.address = "http://127.0.0.1:%d" % self.server.getsockname()[1]
        threading.Thread(target=self.accept, daemon=True).start()

    def accept(self):
        while True:
            client, _ = self.server.accept()
            try:
                far = socket.create_connection(("127.0.0.1", 3000))
            except OSError:
                client.close()
                continue
            merging = threading.Event()                            # a merge call is open on this connection
            for source, target, up in ((client, far, True), (far, client, False)):
                threading.Thread(target=self.pump, args=(source, target, up, merging), daemon=True).start()

    def pump(self, source, target, up, merging):
        try:
            while data := source.recv(65536):
                if merging.is_set() and not up:
                    self.answered.set()
                    merging.clear()
                target.sendall(data)
                if up and b"/merge HTTP/1.1" in data:
                    merging.set()
                    if chance.random() < self.share:
                        time.sleep(chance.uniform(0, 0.5))
                        self.cuts += 1
                        break
        except OSError:
            pass
        for end in (source, target):
            try:
                end.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass


def chaos():
    """Cuts six of ten merge calls and kills the service seven times. The merge timeout is short, so that it ends within a minute or two."""
    j, repositories = LAB["journal"], [tenant(f"chaos-{n}") for n in range(4)]
    line = Line(0.6)
    one = service("chaos", *repositories, forge=line.address, interval="200ms", merge_timeout="6s").start("service-chaos.log")
    try:
        work = [pool.submit(lambda t=t: [approved(t, f"app-{n}") for n in range(5)]) for t in repositories]
        for _ in range(7):
            time.sleep(chance.uniform(2, 12))
            one.stop(kill=True)
            one.start("service-chaos.log")
        asked = [(t, r) for t, w in zip(repositories, work) for r in w.result()]
        until(lambda: all(j.result(r["operation"]) == "merged" for _, r in asked), "every operation to end", 240, 0.5)
    finally:
        one.stop()
    by_name = {t.name: merges(t) for t in repositories}
    for t, r in asked:
        assert by_name[t.name].get(r["head"]) == j.state(r["operation"])["merge_commit"], r
    assert sum(map(len, by_name.values())) == len(asked), "main holds a merge that nobody asked for"
    log = collections.Counter(e["msg"] for e in one.entries())
    return (f"{len(asked)} operations merged exactly once; {line.cuts} cut calls, {log['the merge has no clear answer']} without a clear answer, "
            f"{log['found the merge on main']} found on main afterwards, {log['the merge never reached main']} tried again")


@check("the merge service settles every operation although its merge calls are cut and it is killed seven times")
def _():
    return LAB["chaos"].result()


@check("a forge with one processor delays merges longer, but not more than its other answers")
def _():
    run("docker", "update", "--cpu-period", "100000", "--cpu-quota", "100000", "sanad-forge")
    try:
        phase = cut_calls("slow", 10, 20)
        time.sleep(10)
        longest, text = summary(judge("slow", phase), phase)
    finally:
        run("docker", "update", "--cpu-quota", "-1", "sanad-forge")
    print(f"      {text}")
    ratio = longest / phase["slowest_fetch"]
    # The service trusts a quiet minute only if every fetch in it took less than 5 seconds.
    assert ratio * 5 < 60, f"a merge can be {ratio:.1f} times as late as the slowest fetch, so 60 s are too short"
    return f"longest delay {longest:.2f} s, {ratio:.1f} times the slowest fetch"


def standstill(name):
    """Freezes the forge as soon as the first of eight merges is answered, so that the others
    are nearly done. Returns what became of every call that was open then."""
    j, repositories, line = LAB["journal"], [tenant(f"{name}-{n}") for n in range(8)], Line()
    asked = list(pool.map(lambda t: approved(t, "web"), repositories))
    watches = {str(r["operation"]): Watch(t) for t, r in zip(repositories, asked)}
    one = service(name, *repositories, forge=line.address, interval="100ms", merge_timeout="20s").start(f"service-{name}.log")
    assert line.answered.wait(60), "no merge was answered"
    run("docker", "pause", "sanad-forge")
    stopped = time.monotonic()
    try:
        time.sleep(40)                                             # longer than the service waits for an answer, and than its merge timeout
    finally:
        run("docker", "unpause", "sanad-forge")
    woke = time.monotonic()
    try:
        until(lambda: all(j.result(r["operation"]) == "merged" for r in asked), "every operation to end", 120, 0.2)
    finally:
        one.stop()
        for watch in watches.values():
            watch.stop()
    # Had the service given up too early, the forge would now refuse its second call for a merged proposal, and the operation could never end.
    for t, r in zip(repositories, asked):
        assert merges(t) == {r["head"]: j.state(r["operation"])["merge_commit"]}, f"the journal and main disagree: {r}"
    cut, found, again = ([e["operation"] for e in one.entries() if e["msg"] == message]
                         for message in ("the merge has no clear answer", "found the merge on main", "the merge never reached main"))
    assert sorted(found + again) == sorted(cut), (cut, found, again)
    after = [watches[o].seen[0]["at"] - woke for o in found if watches[o].seen[0]["at"] > stopped + 1]
    print(f"      it stood still for {woke - stopped:.0f} s while {len(cut)} merge calls were open: {len(found) - len(after)} had just reached main, "
          f"{len(after)} reached it afterwards" + (f" within {max(after):.1f} s" if after else "") + f", and {len(again)} never did and were sent again", flush=True)
    return len(cut), len(after)


@check("a forge that stands still during a merge, for longer than the merge timeout")
def _():
    # The dangerous call is the one whose merge appears after the forge went on. Chance decides
    # whether a standstill catches one, so repeat it until that has happened.
    calls = 0
    for n in range(5):
        cut, after = standstill(f"still-{n}")
        calls += cut
        if after:
            return f"all of the {calls} open calls were settled correctly, also {after} whose merge appeared afterwards"
    raise AssertionError("no standstill caught a merge that appears afterwards, so the dangerous case is untested")


if __name__ == "__main__":
    main()
