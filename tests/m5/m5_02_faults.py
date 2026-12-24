#!/usr/bin/env python3
"""Package 5.2: every fault from F01 to F28, each once.

    lab/venv/bin/python -B tests/m5/m5_02_faults.py            # through scripts/evidence.py 5.2, about twenty minutes

Most faults have a check in the earlier milestones already, or in another package of M5. FAULTS names it.
The last check of this script looks into the evidence whether each of them has passed with the code of
this commit, and writes faults.json. So this script comes last. The faults that have no such check are here:
the cluster's API is away for the controller (F08), a worker is drained (F11), somebody foreign or an
administrator is in the controller's way (F15 and F16), two people want different things at the same moment
(F17), and the monitoring itself is away (F28).

--open lists what is still missing, and runs nothing. --only F08,F11 is a trial of these two.
"""
import argparse
import json
import pathlib
import re
import sys
import threading
import time
import urllib.parse
import urllib.request

import bench
from bench import OTHERS, SMALL, WORKERS, Probe, good, m1, spec
import figures
from lib import ROOT, check, evidence, kubectl, main, objects, run, until
import test_kubernetes as k8s

options = argparse.ArgumentParser()
options.add_argument("--open", action="store_true")
options.add_argument("--only", help="the faults of a trial, with commas between them")
options = options.parse_args()
sys.argv[1:] = []

# What each fault is, and which checks show the behavior that the design wants. A package with a word in capitals is a make command.
FAULTS = {
    "F01": ("A Pod of an app is gone", [("5.5", "a Pod of the app is deleted, and another one takes its place")]),
    "F02": ("The active controller is gone, or it is paused and comes back", [
        ("5.5", "the leading controller is killed when a release has just arrived, and the second one finishes it"),
        ("1.5", "a paused leader wakes up in the middle of the rollout that the second replica has begun")]),
    "F03": ("The API dies after it has accepted a request, and its answer is lost", [("2.3", "the API dies after the commit and before its answer, 10 times: the same request then gives the same operation")]),
    "F04": ("A worker dies between the forge and the journal", [
        ("2.4", "the worker is killed at every step of a proposal: one proposal exists, and the journal has its number"),
        ("2.6", "killed at every step of a merge: the operation still ends in the one correct state")]),
    "F05": ("The database stands still", [("2.3", "while the database stands still, the API says so within its deadline, and works again afterwards")]),
    "F06": ("The forge is away", [
        ("2.4", "while the forge is away, the operation says so, and the worker goes on by itself afterwards"),
        ("2.7", "the forge is away: nothing that runs is called unhealthy, and everything is Ready again afterwards"),
        ("M0-05", "nothing merges during ten minutes without a merge service, and both proposals merge afterwards")]),
    "F07": ("Argo CD stands still", [("2.7", "Argo CD stands still: after 30 seconds every app is Unknown, and its last health is still shown")]),
    "F08": ("The cluster's API is away for the controller", [("5.2", "the cluster's API is away in the middle of a rollout: nothing is called Ready too early, the app answers, and the rollout ends afterwards")]),
    "F09": ("An image is wrong or cannot be had", [
        ("2.7", "no room, a missing image and a crash: each has its own reason, and the last release goes on serving"),
        ("3.1", "without a signature and a provenance by the right people for this very image, nothing is copied or approved")]),
    "F10": ("A new release is never healthy", [("3.3", "a release that never becomes Ready: the rollback is refused until its operation is closed, and then reaches Ready")]),
    "F11": ("A worker is drained", [("5.2", "a worker is drained: the app keeps the Pods that its owner wants, everything runs elsewhere, and nobody notices")]),
    "F12": ("A worker is gone without a word", [("5.5", "a worker is gone without a word, and the app is whole on the others")]),
    "F13": ("The load figures are away", [("5.5", "without metrics the number of Pods stays as it is, the platform says why, and scaling goes on when they are back")]),
    "F14": ("The registry is away", [
        ("2.6", "while the registry is away, only the operation with the new image waits"),
        ("M0-09", "while the registry is down: approved images start from the cache, new ones wait, and nothing else is held up")]),
    "F15": ("Something foreign has the name of an app's resource", [("5.2", "the controller leaves something foreign with the app's name alone and says so, and it undoes what somebody changed by hand")]),
    "F16": ("An administrator changes a resource by hand", [("5.2", "the controller leaves something foreign with the app's name alone and says so, and it undoes what somebody changed by hand")]),
    "F17": ("Two changes at the same moment, or one outside the platform", [
        ("5.2", "two people want different things for one app at the same moment, 20 times: one is accepted, the other hears why, and nothing is lost"),
        ("2.6", "after a change outside the platform nothing merges, until main has its recorded content again")]),
    "F18": ("The quota or the workers have no room", [("2.7", "no room, a missing image and a crash: each has its own reason, and the last release goes on serving")]),
    "F19": ("The disk is full", [("4.5", "the monitoring runs, and a full disk is noticed")]),
    "F20": ("The platform comes back from its copies in a new place", [("5.3", "a new change gets from the request to Ready in the new lab, and the clock stops")]),
    "F21": ("A restart during a removal, and the same name again", [
        ("3.4", "during the drain: a late create brings the app back, the merge service is killed twice, and the app is still gone at the end"),
        ("3.4", "the name is used again: the new app has its own life, and the old spec is refused in every way")]),
    "F22": ("What the rules of the cluster read is away, or somebody switches one off", [
        ("M4-checkpoint", "admission needs a registered, matching lifecycle and refuses when the register is missing"),
        ("M4-checkpoint", "Argo CD's own account cannot write, so switching impersonation off fails closed")]),
    "F23": ("One tenant floods the API and the queue", [("3.5", "alpha floods the API and the queue: beta is served as before, alpha is told to wait, and nothing grows without end")]),
    "F24": ("A sign-in has ended, is for somebody else, or lost its role", [
        ("2.2", "a token works until it ends, and not a second longer"),
        ("2.2", "a token for another audience is refused, although Keycloak signed it for the same person"),
        ("2.2", "a role that is taken away counts from the next request on, with the same token")]),
    "F25": ("An image has no signature, or one by somebody else", [
        ("3.1", "without a signature and a provenance by the right people for this very image, nothing is copied or approved"),
        ("M0-09", "b, c and the revoked image are refused as a Pod made by hand, and as an Application")]),
    "F26": ("A tenant reaches for something of another tenant", [
        ("3.5", "API: every route answers a foreign tenant and a foreign operation like ones that do not exist"),
        ("3.5", "network: from alpha, neither the app of beta nor a part of the platform can be reached"),
        ("3.5", "secrets: a reference to the secret of beta fails like one to a secret that nobody has")]),
    "F27": ("A restore, and the registry has lost an image", [("4.5", "an image that the registry had lost is there again, with its signature and its provenance")]),
    "F28": ("The monitoring is away", [("5.2", "Prometheus is away: a change gets to Ready as always, the watchdog falls silent, and the figures go on with a gap")]),
}
LAB = {}


def passed(package, text, here):
    """The newest run with the code of this commit in which this check has passed, and every other one too. Its folder, or None."""
    milestone = "m" + re.search(r"\d", package)[0]
    for folder in sorted((ROOT / "evidence" / milestone / package).glob("*Z"), reverse=True):
        try:
            of = json.loads((folder / "run.json").read_text())
            said = (folder / "output.txt").read_text()
        except (OSError, ValueError):
            continue
        ok = re.search(rf"^(pass  |--- PASS: ){re.escape(text)}", said, re.M)
        if ok and of["result"] == "passed" and bench.code(of["commit"]) == here:
            return str(folder.relative_to(ROOT))
    return None


def known(also=()):
    """{fault: {check: folder}}. also has the checks of this very run that have passed."""
    here, out = bench.code("HEAD"), {}
    for fault, (_, checks) in FAULTS.items():
        out[fault] = {f"{package}: {text}": str(evidence("")) if text in also else passed(package, text, here) for package, text in checks}
    return out


if options.open:
    for fault, checks in known().items():
        for text, folder in checks.items():
            if not folder:
                print(f"{fault}  {text}")
    sys.exit()


@check("the lab runs the code of this commit, and all apps are Ready")
def _():
    said = bench.candidate()
    LAB["images"] = found = bench.images()
    LAB["alpha"], LAB["beta"] = alpha, beta = bench.teams()
    bench.approved(alpha, found["probe"], found["still"])
    for app in OTHERS:
        beta.has(app, spec(found["still"], 1, SMALL))
    alpha.has("bench", spec(found["a"]))
    LAB["passed"] = []
    return said


def fault(name):
    """The check of this fault. A trial with --only leaves the others out."""
    return check(FAULTS[name][1][0][1]) if not options.only or name in options.only.split(",") else lambda fn: fn


def done(text):
    LAB["passed"].append(text)


def serving(app="bench"):
    return [p for p in objects("pods", "-n", LAB["alpha"].name, "-l", f"sanad.internal/app={app}") if k8s.is_ready(p) and not p["metadata"].get("deletionTimestamp")]


def names_on_workers():
    """In a new lab, both Pods of the cluster's name service run beside the control plane, because its node is the first one. F08 is
    about the API, and it freezes that node. With the name service on it, nobody could look up the app either, and that is another fault."""
    name = ("deployment/coredns", "-n", "kube-system")
    where = lambda: [p["spec"].get("nodeName") for p in objects("pods", "-n", "kube-system", "-l", "k8s-app=kube-dns") if k8s.is_ready(p) and not p["metadata"].get("deletionTimestamp")]
    fits = lambda: len(where()) == 2 and set(where()) <= set(WORKERS)
    if not fits():
        kubectl("cordon", "sanad-control-plane")
        try:
            kubectl("rollout", "restart", *name)
            kubectl("rollout", "status", *name, "--timeout=120s")
            until(fits, "the name service on the workers", 60)
        finally:
            kubectl("uncordon", "sanad-control-plane")


@fault("F08")
def _():
    alpha, found, seconds = LAB["alpha"], LAB["images"], 90
    names_on_workers()
    client = Probe(alpha.name, found["probe"], label="asked-F08", service="10,5s,http://bench/")
    before = {p["metadata"]["name"]: sum(c["restartCount"] for c in p["status"]["containerStatuses"]) for p in objects("pods", *m1.CONTROLLER)}
    operation = alpha.request("bench", spec(found["b"], FIXTURE_ATTEMPT="F08"))
    release = f"rel-{operation}"
    alpha.approve(operation)
    until(lambda: alpha.kubectl("get", "applications.sanad.internal", "bench", "-o", "jsonpath={.spec.release.id}") == release, "the release in the cluster", 120, 0.02)
    moment, states = time.monotonic(), []
    run("docker", "pause", "sanad-control-plane")
    try:
        while time.monotonic() - moment < seconds:                  # the platform's own API still answers, because it reads the journal
            health, now = alpha.app("bench")["health"], alpha.operation(operation)
            states.append((round(time.monotonic() - moment), now["state"], health["status"], health.get("reason"), health.get("lastKnown")))
            assert not now["final"], ("the operation has ended, although nobody can see the cluster", states[-1])
            time.sleep(2)
    finally:
        run("docker", "unpause", "sanad-control-plane")
    back = time.monotonic()
    assert [s for s in states if s[2] == "Unknown"] and all(s[2] == "Unknown" and s[4] for s in states if s[0] > 45), states
    alpha.reach(operation, "Ready", timeout=300)
    took = time.monotonic() - back
    live = json.loads(alpha.kubectl("get", "applications.sanad.internal", "bench", "-o", "json"))
    assert live["status"]["observedGeneration"] == live["metadata"]["generation"] and live["status"]["release"]["id"] == release, live["status"]
    pods = serving()
    assert len(pods) == 3 and {p["metadata"]["annotations"]["sanad.internal/release-id"] for p in pods} == {release}
    until(m1.two_replicas, "both replicas of the controller", 180, 1)
    # It asks again after pauses that become longer, so its log stays short.
    lines = {p["metadata"]["name"]: len(kubectl("logs", p["metadata"]["name"], "-n", "platform-system", f"--since={round(time.monotonic() - moment)}s").splitlines()) for p in objects("pods", *m1.CONTROLLER)}
    assert max(lines.values()) < 300, lines
    time.sleep(5)
    client.stop()
    asked = client.answers("service", moment, back)
    impact = figures.gaps([(a.due, a.done, good(a)) for a in asked])
    evidence("F08.json").write_text(json.dumps({"states": states, "seconds_until_ready": took, "log_lines": lines, "restarts_before": before, "impact": impact}, indent=1) + "\n")
    assert impact["requests"] >= seconds * 10 - 20 and not impact["failed"], impact
    done(FAULTS["F08"][1][0][1])
    return f"{seconds} s without the API, Unknown after {next(s[0] for s in states if s[2] == 'Unknown')} s, Ready {took:.0f} s after it was back. {impact['requests']} requests, all answered"


@fault("F11")
def _():
    alpha, found, node = LAB["alpha"], LAB["images"], WORKERS[0]
    wanted = {**spec(found["a"], FIXTURE_ATTEMPT="F11"), "disruption": {"minAvailable": 2}}
    # All three Pods come to one worker, so that the drain has to wait for the new ones.
    for other in WORKERS[1:]:
        kubectl("cordon", other)
    try:
        alpha.release("bench", wanted)
        until(lambda: len(serving()) == 3 and {p["spec"]["nodeName"] for p in serving()} == {node}, "three Pods on one worker", 120)
    finally:
        for other in WORKERS[1:]:
            kubectl("uncordon", other)
    client = Probe(alpha.name, found["probe"], label="asked-F11", service="10,5s,http://bench/")
    count = m1.Changes("deployment", "bench", "-n", alpha.name, path="{.status.availableReplicas}")
    here = {p["metadata"]["uid"]: f"{p['metadata']['namespace']}/{p['metadata']['name']}" for p in objects("pods", "-A", "--field-selector", f"spec.nodeName={node}")
            if p["metadata"].get("ownerReferences", [{"kind": "Node"}])[0]["kind"] not in ("DaemonSet", "Node")}
    until(lambda: count.seen, "the first number", 30, 0.1)
    began = time.monotonic()
    try:
        out = run("kubectl", "--context", "kind-sanad", "drain", node, "--ignore-daemonsets", "--delete-emptydir-data", "--timeout=300s", ok=False)
        took = time.monotonic() - began
        evidence("F11-drain.txt").write_text(out.stdout + out.stderr)
        assert out.returncode == 0 and "would violate the pod's disruption budget" in out.stderr, "the drain did not have to wait: " + out.stderr[-600:]
        until(lambda: len(serving()) == 3 and node not in {p["spec"]["nodeName"] for p in serving()}, "three Pods elsewhere", 180)
        until(lambda: not [p for p in objects("pods", "-A") if p["metadata"]["uid"] in here], "every Pod to have left the worker", 120)
        until(lambda: alpha.app("bench")["health"]["status"] == "Ready" and alpha.app("bench")["health"]["replicas"]["available"] == 3, "the app to be whole", 120)
        time.sleep(5)
        fewest = min(int(v or 0) for v in count.since(0))
        client.stop()
    finally:
        kubectl("uncordon", node)
    impact = figures.gaps([(a.due, a.done, good(a)) for a in client.answers("service", began)])
    evidence("F11.json").write_text(json.dumps({"moved": sorted(here.values()), "seconds": took, "fewest": fewest, "impact": impact}, indent=1) + "\n")
    assert fewest >= 2 and not impact["failed"], (fewest, impact)
    until(m1.two_replicas, "both replicas of the controller", 180, 1)
    alpha.release("bench", spec(found["a"], FIXTURE_ATTEMPT="after-F11"))       # Argo CD and the controller have moved as well, and still work
    done(FAULTS["F11"][1][0][1])
    return f"{len(here)} Pods moved in {took:.0f} s. The app never had fewer than {fewest}. {impact['requests']} requests, all answered"


@fault("F15")
def _():
    names = ("TestAForeignServiceIsReportedAndLeftAlone", "TestANameThatIsTakenInTheMeantimeIsLeftAlone", "TestAForeignAutoscalerStopsTheSwitch", "TestChangesByHand", "TestAContestedFieldIsNotFoughtOver")
    out = run("go", "test", "-count=1", "-p", "4", "-v", "-run", f"^({'|'.join(names)})$", "./internal/application/reconcile", ok=False, CONTEXT="kind-sanad")
    evidence("F15-F16.txt").write_text(out.stdout + out.stderr)
    assert out.returncode == 0 and set(re.findall(r"^--- PASS: (\w+)", out.stdout, re.M)) == set(names), out.stdout[-1500:] + out.stderr[-500:]
    done(FAULTS["F15"][1][0][1])
    return f"{len(names)} tests of the controller's loop, on this cluster"


@fault("F17")
def _():
    alpha, found, seen = LAB["alpha"], LAB["images"], []
    dana, epoch = alpha.developer, alpha.developer.call("GET", "/v1/platform")[1]["recoveryEpoch"]
    before = alpha.app("bench")
    for number in range(20):
        gate, answers = threading.Barrier(2), {}

        def ask(who):
            gate.wait()
            answers[who] = dana.request(alpha.path("bench", "changes"), {"baseRelease": before["desiredRelease"], "spec": spec(found["a"], FIXTURE_WISH=f"{who}-{number}")}, epoch=epoch)
        both = [threading.Thread(target=ask, args=(who,)) for who in ("one", "two")]
        for one in both:
            one.start()
        for one in both:
            one.join()
        [winner], [loser] = [[w for w, (status, _) in answers.items() if status == wanted] for wanted in (202, 409)]
        assert answers[loser][1]["code"] == "app_operation_in_progress", answers[loser]
        seen.append(winner)
        alpha.close(answers[winner][1]["id"])
    # One change is merged. Whoever still starts from the release before it hears that, instead of undoing it.
    first = alpha.release("bench", spec(found["a"], FIXTURE_WISH="kept"))
    status, answer = dana.request(alpha.path("bench", "changes"), {"baseRelease": before["desiredRelease"], "spec": spec(found["a"], FIXTURE_WISH="too late")}, epoch=epoch)
    assert (status, answer["code"]) == (409, "base_revision_conflict"), (status, answer)
    after = alpha.app("bench")
    assert after["desiredRelease"] == f"rel-{first}" and after["spec"]["config"]["nonSecret"] == {"FIXTURE_WISH": "kept"}, after
    done(FAULTS["F17"][1][0][1])
    return f"the first one won {seen.count('one')} times and the second one {seen.count('two')} times"


@fault("F28")
def _():
    alpha, found, box = LAB["alpha"], LAB["images"], "sanad-monitoring-prometheus-1"

    def ask(port, path, **query):
        with urllib.request.urlopen(f"http://127.0.0.1:{port}{path}?{urllib.parse.urlencode(query)}", timeout=10) as answer:
            return json.load(answer)
    watchdog = lambda: [a for a in ask(9093, "/api/v2/alerts") if a["labels"]["alertname"] == "Watchdog"]
    until(watchdog, "the watchdog in Alertmanager", 120)
    began = time.time()
    run("docker", "stop", box)
    try:
        moment = time.monotonic()
        alpha.release("bench", spec(found["b"], FIXTURE_ATTEMPT="F28"))
        changed = time.monotonic() - moment
        assert alpha.app("bench")["health"]["status"] == "Ready"
        until(lambda: not watchdog(), "the watchdog to fall silent", 600, 2)
        silent = time.monotonic() - moment
    finally:
        run("docker", "start", box)
    up = lambda: [r for r in ask(9090, "/api/v1/query", query="up")["data"]["result"]]
    until(lambda: up() and all(r["value"][1] == "1" for r in up()), "every source of figures to answer again", 180)
    until(watchdog, "the watchdog to come back", 180)
    back = time.time()
    # The figures from before are still there, and those of the time without Prometheus are missing and not invented.
    times = [float(t) for t, _ in ask(9090, "/api/v1/query", query=f'up{{part="prometheus"}}[{round(back - began + 300)}s]')["data"]["result"][0]["values"]]
    gap = max(b - a for a, b in zip(times, times[1:]))
    assert min(times) < began and abs(gap - silent) < 90, (gap, silent, min(times) - began)
    evidence("F28.json").write_text(json.dumps({"seconds_for_the_change": changed, "watchdog_silent_after": silent, "gap_in_the_figures": gap}, indent=1) + "\n")
    done(FAULTS["F28"][1][0][1])
    return f"the change took {changed:.0f} s, the watchdog was silent after {silent:.0f} s, and the figures have a gap of {gap:.0f} s"


@check("every fault from F01 to F28 has a check that has passed with this code")
def _():
    out = known(LAB["passed"])
    evidence("faults.json").write_text(json.dumps({fault: {"what": FAULTS[fault][0], "checks": checks} for fault, checks in out.items()}, indent=1) + "\n")
    missing = [f"{fault} {text}" for fault, checks in out.items() for text, folder in checks.items() if not folder]
    assert list(out) == [f"F{n:02}" for n in range(1, 29)] and not missing, missing
    return f"{sum(len(checks) for checks in out.values())} checks for 28 faults"


if __name__ == "__main__":
    main()
