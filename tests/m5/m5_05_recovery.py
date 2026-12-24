#!/usr/bin/env python3
"""Package 5.5, section 4 of the protocol: how long it takes until an app is whole again, and what its users notice.

    lab/venv/bin/python -B tests/m5/m5_05_recovery.py                                     # through scripts/evidence.py 5.5, about three hours
    lab/venv/bin/python -B tests/m5/m5_05_recovery.py --only leader,pod --times 1 --around 10    # a trial

    leader   the controller's leading process is killed right after a new release has arrived (F02)
    pod      one of the app's three Pods is deleted (F01)
    worker   the computer under one of the Pods is gone, without a word (F12)
    load     an app that scales gets the load for five Pods, and later none any more
    blind    the same once more, while metrics-server is away for five minutes at the beginning and at the end (F13)

A look every second asks the cluster and the platform. The recovery ends with the first of five good looks
in a row. A client in the cluster asks the app ten times a second, from a minute before until a minute after.
recoveries.csv has one line for each run, and looks.csv one for each look.

Argo CD has one controller in the lab, and Kubernetes does not replace it while its worker is only silent.
So if that worker is the lost one, the platform says Unknown until it is back. Its other parts are replaced
like every Pod, and the platform says Unknown until then. That is why the loss of a worker counts until the
cluster shows a whole app, and the platform's own word is written down beside it.
"""
import argparse
import contextlib
import itertools
import json
import random
import sys
import threading
import time

import bench
from bench import OTHERS, SMALL, WORKERS, Probe, Schedule, Table, good, lab, m1, spec
import figures
from lib import check, evidence, kubectl, main, objects, run, until
import test_kubernetes as k8s

TIMES = {"leader": 5, "pod": 5, "worker": 3, "load": 5, "blind": 1}
options = argparse.ArgumentParser()
options.add_argument("--only", default=",".join(TIMES))
options.add_argument("--times", type=int, help="runs of each case, in a trial")
options.add_argument("--around", type=float, default=60, help="seconds of requests before and after")
options.add_argument("--calm", type=float, default=600, help="seconds of requests after the load has ended")
options.add_argument("--away", type=float, default=300, help="seconds without metrics")
options = options.parse_args()
sys.argv[1:] = []
CASES = {case: options.times or TIMES[case] for case in options.only.split(",")}
TRIAL = CASES != TIMES or (options.around, options.calm, options.away) != (60, 600, 300)
LAB, chance = {}, random.Random(figures.SEED)
METRICS = ("deployment/metrics-server", "-n", "kube-system")


def auto(image):
    """The scaling of contracts/fixtures/auto-scaling.yaml."""
    return {**spec(image), "scaling": {"mode": "auto", "minReplicas": 2, "maxReplicas": 5, "targetCPUUtilization": 65}}


def pods(app):
    """Name, worker and number of every Pod that serves: it is ready, and nobody has asked it to stop."""
    found = objects("pods", "-n", LAB["alpha"].name, "-l", f"sanad.internal/app={app}")
    return {p["metadata"]["uid"]: (p["metadata"]["name"], p["spec"].get("nodeName")) for p in found if k8s.is_ready(p) and not p["metadata"].get("deletionTimestamp")}


class Looks:
    """Asks every second whether everything is whole again, and remembers what the platform has said. The platform has
    to say so as well, unless a run leaves that out."""

    def __init__(self, case, number, app, count, whole, platform):
        self.found, self.lock, self.case, self.number, self.app, self.count, self.whole, self.platform = {}, threading.Lock(), case, number, app, count, whole, platform
        self.schedule = Schedule(1, 3600, self.look, workers=8, first=time.monotonic())
        self.began = self.schedule.first

    def look(self, number, due):
        said, ready, there = "", False, False
        try:
            health = LAB["alpha"].app(self.app)["health"]
            said = f"{health['status']} {health.get('reason', '')} {health['replicas'].get('available')} of {health['replicas'].get('desired')}"
            # What the platform saw before the fault does not count.
            ready = health["status"] == "Ready" and health["replicas"]["available"] == self.count and bench.age(health["observedAt"]) < time.monotonic() - self.began
            there = bool(self.whole())
        except Exception as error:
            said += f" {error!r}"[:200]
        done = time.monotonic()
        with self.lock:
            self.found[number], self.said = (done, there and (ready or not self.platform), ready, said), said
        LAB["looks"].add(case=self.case, number=self.number, second=number, seconds=done - self.began, whole=there, ready=ready, said=said)

    def end(self):
        """When the first of five good looks in a row was done. All looks before it have to be there."""
        with self.lock:
            known = [self.found[n] for n in range(len(self.found)) if n in self.found]
            complete = len(known) == len(self.found)
        return figures.first_of_five([look[:2] for look in known]) if complete else None

    def wait(self, limit):
        try:
            return until(self.end, "five good looks in a row", limit, 0.2)
        except AssertionError:
            return None

    def word(self):
        """Since when the platform calls the app Ready again, and when it had stopped doing so. For half a minute, neither the
        cluster nor the platform notices the loss of a worker. So only the last looks count, five in a row at least."""
        with self.lock:
            known = [self.found[n] for n in sorted(self.found)]
        row = list(itertools.takewhile(lambda look: look[2], reversed(known)))
        return row[-1][0] if 5 <= len(row) else None, next((look[0] for look in known if not look[3].startswith("Ready")), None)


def measure(case, number, app, count, hurt, whole, node=WORKERS[2], platform=True, patience=0, goes_on=False):
    """One run. hurt does the damage and returns its moment. Returns (seconds, when it was, when it was over, the client).
    The client ends with the run, unless somebody still needs its questions. The next run would share the app with it, and
    the tenant's quota has no room for the clients of all runs. patience is how long the platform's own word may come later."""
    alpha = LAB["alpha"]
    client = Probe(alpha.name, LAB["images"]["probe"], node, f"asked-{case}", service=f"10,5s,http://{app}/")
    time.sleep(options.around)
    began = hurt()
    looks = LAB["last"] = Looks(case, number, app, count, whole, platform)
    over = looks.wait(figures.LIMITS.get(case, {"each": 600})["each"] + 60)
    with contextlib.suppress(AssertionError):
        until(lambda: platform or looks.word()[0], "the platform to say it as well", patience, 0.2)
    looks.schedule.stop()
    time.sleep(options.around)
    if not goes_on:
        client.stop()
    return over and over - began, began, over, client


def note(case, number, seconds, began, over, client, detail=""):
    """What people have noticed goes into the same line as the time."""
    seen = client.answers("service", began - options.around, (over or time.monotonic()) + options.around)
    impact = figures.gaps([(a.due, a.done, good(a)) for a in seen])
    LAB["table"].add(case=case, number=number, seconds=seconds, correct=seconds is not None, detail=detail, **impact)
    print(f"      {case} {number}: {'not in time' if seconds is None else f'{seconds:.1f} s'}, {impact}{', ' + detail if detail else ''}", flush=True)
    return seconds


def whole(app, count, without=(), node=None):
    """This many Pods serve, and none of them is one of the lost ones."""
    def fits():
        found = pods(app)
        return len(found) == count and not set(found) & set(without) and node not in {n for _, n in found.values()}
    return fits


def names_on_two_workers():
    """The cluster's name service has two Pods, as far apart as possible. After a drain, both can be on one worker, and
    without that one nobody finds any app."""
    name = ("deployment/coredns", "-n", "kube-system")
    where = lambda: {p["spec"].get("nodeName") for p in objects("pods", "-n", "kube-system", "-l", "k8s-app=kube-dns") if k8s.is_ready(p) and not p["metadata"].get("deletionTimestamp")}
    if len(where()) < 2:
        kubectl("rollout", "restart", *name)
        kubectl("rollout", "status", *name, "--timeout=120s")
        until(lambda: len(where()) == 2, "the name service on two workers", 60)


@check("the lab runs the code of this commit, and all apps are Ready")
def _():
    said = bench.candidate()
    LAB["images"] = found = bench.images()
    LAB["alpha"], LAB["beta"] = alpha, beta = bench.teams()
    bench.approved(alpha, found["probe"], found["still"])
    for app in OTHERS:
        beta.has(app, spec(found["still"], 1, SMALL))
    alpha.has("bench", spec(found["a"]))
    if {"load", "blind"} & CASES.keys():
        alpha.has("load", auto(found["a"]))
    m1.two_replicas()
    names_on_two_workers()
    LAB["table"] = Table("recoveries.csv", "case", "number", "seconds", "correct", "requests", "failed", "slow", "longest_without", "detail")
    LAB["looks"] = Table("looks.csv", "case", "number", "second", "seconds", "whole", "ready", "said")
    LAB["scaling"] = Table("scaling.csv", "case", "number", "grown", "calm", "fewest", "failed", "wanted")
    return said


@check("the leading controller is killed when a release has just arrived, and the second one finishes it")
def _():
    alpha, found, late = LAB["alpha"], LAB["images"], []
    for number in range(1, CASES.get("leader", 0) + 1):
        until(m1.two_replicas, "both replicas of the controller", 120, 1)
        lost = {}

        def hurt():
            operation = alpha.request("bench", spec(found["ab"[number % 2]], FIXTURE_ATTEMPT=f"leader-{number}"))
            lost["release"] = f"rel-{operation}"
            alpha.approve(operation)
            until(lambda: alpha.kubectl("get", "applications.sanad.internal", "bench", "-o", "jsonpath={.spec.release.id}") == lost["release"], "the release in the cluster", 120, 0.02)
            lost["leader"] = m1.leader()
            node, moment = m1.node_of(lost["leader"]), time.monotonic()
            m1.take_down(node, 20)
            return moment

        def done():
            app = alpha.app("bench")
            return app["servingRelease"] == app["desiredRelease"] == lost["release"] and m1.leader() not in ("", lost["leader"]) and whole("bench", 3)()
        if not note("leader", number, *measure("leader", number, "bench", 3, hurt, done)):
            late.append(number)
    assert not late, f"nobody has finished the work in time: {late}"


@check("a Pod of the app is deleted, and another one takes its place")
def _():
    alpha, late = LAB["alpha"], []
    for number in range(1, CASES.get("pod", 0) + 1):
        until(lambda: len(pods("bench")) == 3, "three Pods", 120)
        uid = chance.choice(sorted(pods("bench")))

        def hurt():
            moment = time.monotonic()
            alpha.kubectl("delete", "pod", pods("bench")[uid][0], "--wait=false")
            return moment
        if not note("pod", number, *measure("pod", number, "bench", 3, hurt, whole("bench", 3, [uid]))):
            late.append(number)
    assert not late, f"the app had too few Pods: {late}"


@check("a worker is gone without a word, and the app is whole on the others")
def _():
    alpha, found, late, words = LAB["alpha"], LAB["images"], [], []
    for number in range(1, CASES.get("worker", 0) + 1):
        node, other = WORKERS[number % 3], WORKERS[(number + 1) % 3]
        for again in range(3):                                      # a new release spreads its Pods over all workers again
            alpha.release("bench", spec(found["a"], FIXTURE_ATTEMPT=f"worker-{number}-{again}"))
            until(lambda: len(pods("bench")) == 3, "three Pods", 120)
            if node in {n for _, n in pods("bench").values()}:
                break
        gone = [uid for uid, (_, where) in pods("bench").items() if where == node]
        assert gone, f"the app has no Pod on {node}"
        argo = sorted(p["metadata"]["name"] for p in objects("pods", "-n", "argocd") if p["spec"].get("nodeName") == node)
        blind = "argocd-application-controller-0" in argo

        def hurt():
            moment = time.monotonic()
            run("docker", "kill", node)
            return moment
        try:
            seconds, began, over, client = measure("worker", number, "bench", 3, hurt, whole("bench", 3, gone, node), other, platform=False, patience=30 if blind else 120)
            ready, noticed = LAB["last"].word()
            words.append(figures.told(node, len(gone), argo, noticed and noticed - began, ready and ready - began, LAB["last"].said))
            if not note("worker", number, seconds, began, over, client, detail=words[-1]):
                late.append(number)
        finally:
            run("docker", "start", node)
            kubectl("wait", "--for=condition=Ready", f"node/{node}", "--timeout=180s")
            until(lambda: not [p for p in objects("pods", "-A") if not k8s.is_ready(p) and p["status"]["phase"] != "Succeeded" and "sanad.internal/app" not in p["metadata"].get("labels", {})], "everything to run again", 300, 2)
        names_on_two_workers()
        # It has to notice the end of the fault, and may not say so before. Without Argo CD's controller it cannot see, and claims nothing.
        assert LAB["last"].said.startswith("Unknown") if blind else ready and over and ready >= over - 1, words[-1]
    assert not late, f"the app had too few Pods: {late}"
    return "; ".join(words)


class Scaling:
    """The number of Pods that Kubernetes wants, and the number that serve, from now on."""

    def __init__(self):
        name = ("deployment", "load", "-n", LAB["alpha"].name)
        self.wanted, self.serving = m1.Changes(*name, path="{.spec.replicas}"), m1.Changes(*name, path="{.status.availableReplicas}")
        until(lambda: self.wanted.seen and self.serving.seen, "the first numbers", 30, 0.1)

    def between(self, since, before=float("inf")):
        """Every number that was wanted, and the fewest Pods that served, with the ones that were true at the beginning."""
        def values(watch):
            assert not [t for t in watch.cut if since <= t < before], "a watch has ended by itself, so a number can be missing"
            seen = list(watch.seen)
            return [int(v or 0) for t, v in seen if t < since][-1:] + [int(v or 0) for t, v in seen if since <= t < before]
        return values(self.wanted), min(values(self.serving))

    def stop(self):
        self.wanted.stop()
        self.serving.stop()


def resting():
    """Two Pods, and an autoscaler that sees their load."""
    until(lambda: len(pods("load")) == 2, "the app to come back to two Pods", 900, 2)
    until(lambda: active() == ("True", "ValidMetricFound"), "the autoscaler to have its metrics", 180, 1)


def active():
    found = json.loads(LAB["alpha"].kubectl("get", "hpa", "load", "-o", "json"))["status"].get("conditions", [])
    return next(((c["status"], c["reason"]) for c in found if c["type"] == "ScalingActive"), None)


def work(alpha):
    """Six requests a second, each of which needs 50 ms of a processor. Returns the client, and the moment of its first request."""
    client = Probe(alpha.name, LAB["images"]["probe"], WORKERS[1], "work", work="6,5s,http://load/work?ms=50")
    return client, client.answers("work")[0].sent


def ends(number, case, client, load, numbers, grown):
    """The load ends, and requests go on. The app comes back to two Pods, never has fewer, and nobody notices when Pods stop."""
    load.stop()
    ended = time.monotonic()
    return ended, lambda calm: note_scaling(number, case, client, numbers, grown, ended, calm)


def note_scaling(number, case, client, numbers, grown, ended, calm):
    wanted, fewest = numbers.between(ended)
    failed = figures.gaps([(a.due, a.done, good(a)) for a in client.answers("service", ended)])["failed"]
    LAB["scaling"].add(case=case, number=number, grown=grown, calm=calm, fewest=fewest, failed=failed, wanted=" ".join(map(str, wanted)))
    assert calm and fewest >= 2 and wanted[-1] == 2 and not failed, (calm, fewest, wanted, failed)


def back_to_two(ended):
    """Seconds from the end of the load until two Pods are left, or None."""
    until(lambda: len(pods("load")) == 2, "two Pods", max(options.calm, 600) + 300, 1)
    return time.monotonic() - ended


@check("the load for five Pods comes and ends again: five are ready in time, and then two, with every request answered")
def _():
    alpha, late = LAB["alpha"], []
    for number in range(1, CASES.get("load", 0) + 1):
        resting()
        numbers, load = Scaling(), []

        def hurt():
            client, moment = work(alpha)
            load.append(client)
            return moment
        seconds, began, over, client = measure("load", number, "load", 5, hurt, whole("load", 5), goes_on=True)
        if not note("load", number, seconds, began, over, client):
            late.append(number)
        ended, finish = ends(number, "load", client, load[0], numbers, seconds)
        calm = back_to_two(ended)
        time.sleep(max(0, ended + options.calm - time.monotonic()))
        client.stop()
        finish(calm)
        numbers.stop()
    assert not late, f"there were too few Pods: {late}"


@check("without metrics the number of Pods stays as it is, the platform says why, and scaling goes on when they are back")
def _():
    alpha = LAB["alpha"]
    for number in range(1, CASES.get("blind", 0) + 1):
        resting()
        numbers = Scaling()
        client = Probe(alpha.name, LAB["images"]["probe"], label="asked-blind", service="10,5s,http://load/")
        time.sleep(options.around)
        said = []

        def away(count, act):
            """Takes metrics-server away for five minutes, and does something else at the same time."""
            kubectl("scale", *METRICS, "--replicas=0")
            began = time.monotonic()
            result = act()
            try:
                until(lambda: active()[0] == "False", "the autoscaler to miss its metrics", 180)
                reason = active()[1]
                # New Pods have no figures at first, so the platform waits for a minute on purpose (internal/observer/scene.go).
                health = until(lambda: (h := alpha.app("load")["health"]).get("reason") == "metrics_unavailable" and h, "the platform to say so", 90)
                assert health["status"] == "Ready", health
                said.append(f"{reason}, {health['reason']} after {time.monotonic() - began:.0f} s")
                time.sleep(max(0, began + options.away - time.monotonic()))
                wanted, fewest = numbers.between(began)
                assert set(wanted) == {count} and fewest == count, (wanted, fewest)
            finally:
                kubectl("scale", *METRICS, "--replicas=1")
            kubectl("rollout", "status", *METRICS, "--timeout=180s")
            return result, time.monotonic()
        (load, _), back = away(2, lambda: work(alpha))
        until(lambda: len(pods("load")) == 5, "five Pods", 300)
        grown = time.monotonic() - back
        until(lambda: alpha.app("load")["health"].get("reason") is None, "the platform to have nothing to say", 60)
        time.sleep(options.around)
        numbers.stop()                                              # new watches, because the server closes one after 30 minutes
        numbers = Scaling()
        ended, back = away(5, lambda: (load.stop(), time.monotonic())[1])
        calm = back_to_two(ended)
        client.stop()
        LAB["blind"] = said
        note("blind", number, grown, back - 60, None, client, detail=f"five Pods {grown:.0f} s after the metrics were back. {said}")
        note_scaling(number, "blind", client, numbers, grown, ended, calm)
        numbers.stop()
        return "; ".join(said)


@check("every single run stays within the limit of the protocol")
def _():
    found = figures.report(evidence("recoveries.csv").parent, TRIAL)["recoveries"]
    print(figures.table(found))
    evidence("figures.json").write_text(json.dumps(found, indent=1) + "\n")
    broken = [s for s in found if not s["kept"]]
    assert not broken and {s["cohort"] for s in found} == CASES.keys() - {"blind"}, broken
    return ", ".join(f"{s['cohort']}: at most {s['max']:.0f} s" for s in found)


if __name__ == "__main__":
    main()
