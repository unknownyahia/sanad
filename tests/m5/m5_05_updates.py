#!/usr/bin/env python3
"""Package 5.5, section 2 of the protocol: from the approved merge to Ready, through the platform and with plain Kubernetes.

    lab/venv/bin/python -B tests/m5/m5_05_updates.py                      # through scripts/evidence.py 5.5, about two hours
    lab/venv/bin/python -B tests/m5/m5_05_updates.py --blocks 1 --each 1 --creates 1     # a trial
    ... --cut         # a trial in which every watch ends in the middle of every update, as after 30 to 60 minutes

Ten blocks. Each one has three updates of each kind, and the seed decides in which order the kinds come.
An update is warm if all workers have the image, and cold if none has it. `crictl images` proves that
before each one. Plain Kubernetes gets the same objects in a namespace with the same rules, and a script
applies them at once. updates.csv has one line for each update that has begun.
"""
import argparse
import json
import random
import sys
import time

import yaml

import bench
from bench import OTHERS, SMALL, WORKERS, Probe, Table, lab, m1, on_worker, spec, stock
import figures
from lib import check, evidence, kubectl, main, objects, until

options = argparse.ArgumentParser()
options.add_argument("--blocks", type=int, default=10)
options.add_argument("--each", type=int, default=3, help="updates of each kind in a block")
options.add_argument("--creates", type=int, default=10)
options.add_argument("--cut", action="store_true")
options = options.parse_args()
sys.argv[1:] = []
TRIAL = (options.blocks, options.each, options.creates, options.cut) != (10, 3, 10, False)
COHORTS, LIMIT, NATIVE = ("warm-platform", "cold-platform", "warm-native", "cold-native"), 900, "native"
LAB, order = {}, random.Random(figures.SEED)
RELEASE, FINGERPRINT = r"sanad\.internal/release-id", r"sanad\.internal/spec-fingerprint"


class Watches:
    """What the cluster says about one app, each word with the time at which this script has heard it. The API server
    closes every watch after 30 to 60 minutes. So each block has new ones, like the clients, and one that ends all the
    same begins again."""

    def __init__(self, space, app, platform=True, new=False):
        name = ("deployment", app, "-n", space)
        self.rollout = m1.Changes(*name, path=r'{.metadata.generation} {.status.observedGeneration} {.spec.replicas} {.status.updatedReplicas} {.status.replicas} {.status.availableReplicas} {.spec.template.metadata.annotations.sanad\.internal/release-id}')
        if platform:
            self.argo = m1.Changes("applications.argoproj.io", f"tenant-{space}", "-n", "argocd", path="{.status.sync.revision}")
            self.spec = m1.Changes("applications.sanad.internal", app, "-n", space, path="{.spec.release.id}")
            self.applied = m1.Changes("applications.sanad.internal", app, "-n", space, path='{.status.release.id} {.status.conditions[?(@.type=="ResourcesApplied")].status}')
        if not new:                                                 # a new app is not there yet
            until(lambda: all(w.seen for w in vars(self).values()), "the first word of every watch", 30, 0.05)

    def stop(self):
        for watch in vars(self).values():
            watch.stop()

    def end(self):
        """What the server does after 30 to 60 minutes: kubectl is gone, and nobody has asked for that."""
        for watch in vars(self).values():
            watch.process.kill()

    def cut(self, since):
        """Which watches have ended by themselves since then. A time that one of them has told can be some tenths of a second late."""
        found = [name for name, watch in vars(self).items() if [t for t in watch.cut if t >= since]]
        return f"began again meanwhile: {', '.join(found)}" if found else ""


def first(watch, since, fits):
    """When the watch has first said this, or None."""
    return next((t for t, value in list(watch.seen) if t >= since and fits(value)), None)


def rolled_out(release):
    """All Pods are new and available, none is left over, and Kubernetes says so about the newest spec."""
    def fits(value):
        words = value.split()
        return len(words) == 7 and words[0] == words[1] and len(set(words[2:6])) == 1 and words[6] == release
    return fits


def prepare(kind, reference):
    """Brings all workers into the state that the name of the kind promises. Returns what crictl says then."""
    digest = reference.split("@")[1]

    def proven():
        for worker in WORKERS:
            if kind == "warm":
                on_worker(worker, "crictl", "pull", reference)
            else:
                on_worker(worker, "crictl", "rmi", reference, ok=False)
        there = {w: digest in found for w, found in stock().items()}
        assert set(there.values()) == {kind == "warm"}, there
        return there
    return json.dumps(until(proven, f"every worker to be {kind}", 120, 2))


def quiet(space, app):
    """No old Pod is left from the update before."""
    until(lambda: not [p for p in objects("pods", "-n", space, "-l", f"sanad.internal/app={app}") if p["metadata"].get("deletionTimestamp")], "the old Pods to stop", 120, 0.3)


def pulls(space, since):
    """What the workers have said about the image, for each new Pod."""
    found = [e["message"] for e in objects("events", "-n", space, "--field-selector", "reason=Pulled") if (e.get("lastTimestamp") or e["metadata"]["creationTimestamp"]) >= since]
    return " | ".join(sorted("present" if "already present" in m else m.split(" in ", 1)[1].split(" (")[0] if " in " in m else m[:60] for m in found))


def through_platform(kind, block, number, app="bench", new=False):
    """One update through the platform. A new app counts as a create."""
    alpha, cohort = LAB["alpha"], "create-platform" if new else f"{kind}-platform"
    version = "a" if new else LAB["next"]["platform"]
    row, name = {"cohort": cohort, "block": block, "number": number, "version": version, "correct": False}, f"{cohort}-{block}-{number}"
    if not new:
        quiet(alpha.name, app)
        LAB["next"]["platform"] = "b" if version == "a" else "a"
    row["images"] = prepare(kind, LAB["images"][version])
    asked, began, watch = time.monotonic(), bench.now().strftime("%Y-%m-%dT%H:%M:%SZ"), None
    try:                                                            # from here on, whatever goes wrong counts as a failed update
        operation = row["operation"] = alpha.request(app, spec(LAB["images"][version], FIXTURE_ATTEMPT=name))
        release = f"rel-{operation}"
        before = alpha.forge.main()
        alpha.approve(operation)
        row["review"] = time.monotonic() - asked
        # The clock starts at the last look at main that has not seen the merge yet.
        start, commit = time.monotonic(), None
        while time.monotonic() - start < LIMIT:
            look, commit = time.monotonic(), alpha.forge.main()
            if commit != before:
                break
            start = look
            time.sleep(0.05)
        watch = LAB["watch"] if not new else Watches(alpha.name, app, new=True)
        if options.cut:
            watch.end()
        found = alpha.reach(operation, "Ready", timeout=LIMIT)
        ready = time.monotonic()
        served = until(lambda: next((a.done for a in LAB["probe"].answers(app, since=start) if a.attempt == name and bench.good(a, version)), None), "an answer of the new version", 60, 0.05) if not new else ready
        pods = [p["metadata"]["annotations"] for p in alpha.pods(app)]
        proof = {(p.get("sanad.internal/release-id"), p.get("sanad.internal/spec-fingerprint")) for p in pods}
        [(fingerprint, merged)] = bench.journal("SELECT spec_fingerprint, merge_commit FROM platform.operations WHERE id = %s", operation)
        assert len(pods) == 3 and proof == {(release, fingerprint)} and merged == commit and found["verifiedRevision"], (len(pods), proof, fingerprint, merged, commit)
        argo, there = first(watch.argo, start, lambda v: v == commit), first(watch.spec, start, lambda v: v == release)
        applied, up = first(watch.applied, start, lambda v: v == f"{release} True"), first(watch.rollout, start, rolled_out(release))
        row |= {"seconds": max(ready, served) - start, "correct": True, "argo": argo and argo - start, "spec": there and there - start, "applied": applied and applied - start,
                "pods": up and up - start, "ready": ready - start, "reconcile": applied - there if applied and there else None, "detail": watch.cut(start)}
    except Exception as error:
        row["detail"] = repr(error)[:300]
    row["pulls"] = pulls(alpha.name, began)
    if new and watch:
        watch.stop()
    LAB["table"].add(**row)
    return row


def with_kubernetes(kind, block, number):
    """The same update, but somebody applies the file."""
    version = LAB["next"]["native"]
    LAB["next"]["native"] = "b" if version == "a" else "a"
    row, name = {"cohort": f"{kind}-native", "block": block, "number": number, "version": version, "correct": False}, f"{kind}-native-{block}-{number}"
    quiet(NATIVE, "bench")
    reference = LAB["images"][f"native-{version}"]
    row["images"] = prepare(kind, reference)
    text, began = manifest(reference, name), bench.now().strftime("%Y-%m-%dT%H:%M:%SZ")
    start = time.monotonic()
    try:
        kubectl("apply", "-f", "-", stdin=text)
        if options.cut:
            LAB["native"].end()
        up = until(lambda: first(LAB["native"].rollout, start, rolled_out(name)), "the rollout", LIMIT, 0.05)
        served = until(lambda: next((a.done for a in LAB["probe"].answers("native", since=start) if a.attempt == name and bench.good(a, version)), None), "an answer of the new version", 60, 0.05)
        row |= {"seconds": max(up, served) - start, "correct": True, "pods": up - start, "detail": LAB["native"].cut(start)}
    except Exception as error:
        row["detail"] = repr(error)[:300]
    row["pulls"] = pulls(NATIVE, began)
    LAB["table"].add(**row)
    return row


def manifest(reference, attempt):
    """The objects that the controller has made for the measured app, without the traces of the platform."""
    out = []
    for o in json.loads(json.dumps(LAB["model"])):
        o["metadata"] = {"name": "bench", "namespace": NATIVE, "labels": {"sanad.internal/app": "bench"}}
        o.pop("status", None)
        if o["kind"] == "Deployment":
            pod = o["spec"]["template"]
            pod["metadata"] = {"labels": {"sanad.internal/app": "bench"}, "annotations": {"sanad.internal/release-id": attempt}}
            o["spec"]["selector"] = {"matchLabels": {"sanad.internal/app": "bench"}}
            for spread in pod["spec"].get("topologySpreadConstraints", []):
                spread["labelSelector"] = {"matchLabels": {"sanad.internal/app": "bench"}}
            box = pod["spec"]["containers"][0]
            box["image"], box["env"] = reference, [{"name": "FIXTURE_ATTEMPT", "value": attempt}]
        if o["kind"] == "Service":
            o["spec"] = {k: v for k, v in o["spec"].items() if k in ("type", "ports")} | {"selector": {"sanad.internal/app": "bench"}}
        if o["kind"] == "PodDisruptionBudget":
            o["spec"]["selector"] = {"matchLabels": {"sanad.internal/app": "bench"}}
        out.append(o)
    return json.dumps({"apiVersion": "v1", "kind": "List", "items": out})


def namespace():
    """A namespace with the same rules as the one of a tenant: quota, limits, network, Pod security and approved images."""
    text = (bench.ROOT / "deploy" / "base" / "tenant.yaml").read_text().replace("TENANT", NATIVE)
    kinds = ("Namespace", "ResourceQuota", "LimitRange", "NetworkPolicy")
    return json.dumps({"apiVersion": "v1", "kind": "List", "items": [d for d in yaml.safe_load_all(text) if d and d["kind"] in kinds]})


@check("the lab runs the code of this commit, and both apps answer")
def _():
    said = bench.candidate()
    LAB["images"] = found = bench.images()
    LAB["alpha"], beta = alpha, _ = bench.teams()
    bench.approved(alpha, found["probe"], found["still"], found["native-a"], found["native-b"])
    for app in OTHERS:
        beta.has(app, spec(found["still"], 1, SMALL))
    if alpha.app("web")["spec"]["image"] in (found["a"], found["b"]):       # no other app may keep a measured image on a worker
        alpha.release("web", spec(found["still"], 2, SMALL))
    alpha.release("bench", spec(found["a"], FIXTURE_ATTEMPT="first"))
    LAB["next"] = {"platform": "b", "native": "b"}
    LAB["model"] = [json.loads(kubectl("get", kind, "bench", "-n", alpha.name, "-o", "json")) for kind in ("deployment", "service", "poddisruptionbudget")]
    kubectl("apply", "-f", "-", stdin=namespace())
    until(lambda: kubectl("apply", "-f", "-", stdin=manifest(found["native-a"], "first")), "admission to let the objects in", 60)
    kubectl("rollout", "status", "deployment/bench", "-n", NATIVE, "--timeout=180s")
    evidence("native.json").write_text(json.dumps(json.loads(manifest(found["native-a"], "first")), indent=1) + "\n")
    LAB["table"] = Table("updates.csv", "cohort", "block", "number", "version", "operation", "review", "argo", "spec", "applied", "pods", "ready", "reconcile", "seconds", "correct", "images", "pulls", "detail")
    return said


class Both:
    """One client in each namespace, because the network lets nobody ask across. It is a new pair for each block, so that no log gets too long."""

    def __init__(self):
        probe = LAB["images"]["probe"]
        self.pair = {"bench": Probe(LAB["alpha"].name, probe, label="probe-platform", bench="5,2s,http://bench/"), "native": Probe(NATIVE, probe, label="probe-native", native="5,2s,http://bench/")}

    def answers(self, name, since=0.0, before=float("inf")):
        return self.pair[name].answers(name, since, before)

    def stop(self):
        """Adds what somebody who uses the two apps has noticed in this block."""
        for name, probe in self.pair.items():
            probe.stop()
            LAB["asked"].setdefault(name, []).extend((a.due, a.done, bench.good(a)) for a in probe.answers(name))


@check(f"{options.blocks} blocks with {options.each} updates of each kind")
def _():
    LAB["asked"], began, alpha = {}, time.monotonic(), LAB["alpha"]
    for block in range(1, options.blocks + 1):
        kinds = list(COHORTS)
        order.shuffle(kinds)
        LAB["probe"], LAB["watch"], LAB["native"] = Both(), Watches(alpha.name, "bench"), Watches(NATIVE, "bench", platform=False)
        for cohort in kinds:
            kind, where = cohort.split("-")
            for number in range(1, options.each + 1):
                row = (through_platform if where == "platform" else with_kubernetes)(kind, block, number)
                print(f"      block {block}, {cohort} {number}: {row['seconds']:.1f} s  {row['detail']}".rstrip() if row["correct"] else f"      block {block}, {cohort} {number}: {row['detail']}", flush=True)
        for each in ("probe", "watch", "native"):
            LAB[each].stop()
    done = figures.rows(evidence("updates.csv"))
    assert len(done) == options.blocks * options.each * 4, len(done)
    return f"{(time.monotonic() - began) / 60:.0f} minutes"


@check(f"{options.creates} new apps, one after the other, and each is removed again")
def _():
    alpha, taken, broken = LAB["alpha"], [], []
    for number in range(1, options.creates + 1):
        app = f"new-{bench.forge.RUN}-{number}"
        row = through_platform("warm", 0, number, app, new=True)
        print(f"      {app}: {row['seconds']:.1f} s  {row['detail']}".rstrip() if row["correct"] else f"      {app}: {row['detail']}", flush=True)
        if row["correct"]:
            taken.append(row["seconds"])
        else:
            broken.append((app, row["detail"]))
        try:
            removed = alpha.decommission(app)
            alpha.approve(removed)
            alpha.reach(removed, "Deleted", timeout=300)
        except Exception as error:
            broken.append((app, repr(error)[:300]))
    assert not broken, broken
    return f"{min(taken):.0f} to {max(taken):.0f} s" if taken else "none"


@check("every update was correct, and the times stay within the limits of the protocol")
def _():
    found = figures.report(lib_folder(), TRIAL)
    noticed = {name: figures.gaps(answers) for name, answers in LAB["asked"].items()}
    evidence("figures.json").write_text(json.dumps({**found, "noticed": noticed}, indent=1) + "\n")
    print(figures.table(found["updates"]))
    print(json.dumps(found["stages"], indent=1))
    broken = [s for s in found["updates"] if not s["kept"]]
    assert not broken, broken
    return ", ".join(f"{s['cohort']} {s['p95']:.0f} s" for s in found["updates"]) + f" (p95). Failed requests meanwhile: {({n: f'{g['failed']} of {g['requests']}' for n, g in noticed.items()})}"


def lib_folder():
    return evidence("updates.csv").parent


if __name__ == "__main__":
    main()
