#!/usr/bin/env python3
"""M0-01: does the whole lab fit on this computer, also with one worker stopped?

Starts from nothing: it deletes the lab cluster and stops the services first, then starts
the cluster and each service alone and notes the memory after each one. Stored forge,
database and registry data stays.
"""
import json
import pathlib
import re
import shutil
import statistics
import time
import urllib.request

from lib import available_mb, check, evidence, kubectl, main, objects, run, until

PARTS = ["forge", "database", "registry", "keycloak"]
NEEDED_MB = 2048
table = []


def note(part, seconds=None):
    """The memory in use after things have settled: the median of five samples in ten seconds."""
    time.sleep(8)
    samples = []
    for _ in range(5):
        samples.append(available_mb())
        time.sleep(2)
    free = int(statistics.median(samples))
    before = table[-1][2] if table else free
    table.append((part, before - free, free, seconds))
    evidence("memory-by-part.tsv").write_text("part\tuses_mb\tleft_mb\tstart_s\n" + "".join(
        "\t".join(str(c) for c in row) + "\n" for row in table))
    print(f"      {part:<34} uses {before - free:>5} MB, leaves {free:>5} MB" + (f", started in {seconds:.0f} s" if seconds else ""), flush=True)
    return free


def answers():
    """Every part does its job, and is not merely started."""
    def http(url):
        return urllib.request.urlopen(url, timeout=5).status == 200
    assert http("http://127.0.0.1:3000/api/healthz") and http("http://localhost:5001/v2/"), "forge or registry"
    assert http("http://127.0.0.1:8080/realms/master/.well-known/openid-configuration"), "Keycloak"
    assert run("docker", "exec", "sanad-database", "psql", "-qtAU", "postgres", "-d", "platform", "-c", "select 1") == "1", "database"
    waiting = [p["metadata"]["name"] for p in objects("pods", "-A") if p["status"]["phase"] != "Running"
               or not all(c["ready"] for c in p["status"].get("containerStatuses", [{"ready": False}]))]
    assert not waiting, f"not ready: {waiting}"
    return True


@check("the computer and its Linux are recorded")
def _():
    cpu = pathlib.Path("/proc/cpuinfo").read_text()
    mem = pathlib.Path("/proc/meminfo").read_text()
    print("      processor:", re.search(r"model name\s*: (.+)", cpu)[1] + f", {cpu.count('processor')} threads")
    print("      memory of Linux:", int(re.search(r"MemTotal:\s+(\d+)", mem)[1]) // 1024, "MB")
    for name, folder in (("Linux disk", "/"), ("drive C:", "/mnt/c")):
        if pathlib.Path(folder).exists():
            print(f"      free on {name}: {shutil.disk_usage(folder).free // 2**30} GB")
    for cmd in (["uname", "-r"], ["docker", "version", "--format", "Docker {{.Server.Version}}, containerd {{(index .Server.Components 1).Version}}"]):
        print("     ", run(*cmd))


@check("the lab and the services start one after the other")
def _():
    run("make", "services-stop")
    run("make", "down")
    note("Ubuntu and Docker")
    for part, cmd in [("cluster with Calico and Argo CD", ["make", "lab"])] + [(p, ["make", "services", f"ONLY={p}"]) for p in PARTS]:
        started = time.monotonic()
        out = run(*cmd, timeout=1500)
        with open(evidence("start.log"), "a") as log:
            log.write(f"$ {' '.join(cmd)}\n{out}\n")
        note(part, time.monotonic() - started)
    evidence("containers.txt").write_text(run("docker", "stats", "--no-stream"))


@check("everything runs together and answers")
def _():
    until(answers, "every part", 120)
    pods = objects("pods", "-A")
    evidence("pods.txt").write_text(kubectl("get", "pods", "-A", "-o", "wide"))
    return f"4 nodes, {len(pods)} Pods, {len(PARTS)} services"


@check("at least 2 GB stays free")
def _():
    free = table[-1][2]
    assert free >= NEEDED_MB, f"only {free} MB"
    return f"{free} MB free"


def movable(pods, node):
    """The Pods of a node that have to run elsewhere when it is gone."""
    return {p["metadata"]["uid"]: f"{p['metadata']['namespace']}/{p['metadata']['name']}" for p in pods if p["spec"].get("nodeName") == node
            and p["metadata"].get("ownerReferences", [{"kind": "none"}])[0]["kind"] not in ("DaemonSet", "Node")}


@check("one worker stops, the others take over its Pods, and 2 GB is still free")
def _():
    pods = objects("pods", "-A")
    workers = [n["metadata"]["name"] for n in objects("nodes") if "worker" in n["metadata"]["name"]]
    node = max(workers, key=lambda n: ("argocd-application-controller-0" in str(movable(pods, n)), len(movable(pods, n))))
    lost = movable(pods, node)
    print(f"      stopping {node} with {sorted(lost.values())}", flush=True)
    started = time.monotonic()
    run("docker", "stop", "-t", "5", node)
    try:
        until(lambda: next(c for c in json.loads(kubectl("get", "node", node, "-o", "json"))["status"]["conditions"]
                           if c["type"] == "Ready")["status"] != "True", "the node to be NotReady", 120)
        noticed = time.monotonic() - started
        # Without this mark Kubernetes waits five more minutes, and never moves the Pod of a StatefulSet.
        kubectl("taint", "node", node, "node.kubernetes.io/out-of-service=stopped:NoExecute")

        def moved():
            now = objects("pods", "-A")
            assert not set(lost) & {p["metadata"]["uid"] for p in now}, "old Pods are still listed"
            here = [p for p in now if p["spec"].get("nodeName") != node]
            assert len(movable(now, node)) == 0 and all(p["status"]["phase"] == "Running" and all(
                c["ready"] for c in p["status"].get("containerStatuses", [{"ready": False}])) for p in here), "not all Pods are ready"
            return True
        until(moved, "the Pods to run elsewhere", 240)
        took = time.monotonic() - started
        free = note(f"after {node} stopped")
        evidence("pods-one-worker-stopped.txt").write_text(kubectl("get", "pods", "-A", "-o", "wide"))
        assert free >= NEEDED_MB, f"only {free} MB"
        return f"{len(lost)} Pods ran elsewhere after {took:.0f} s, noticed after {noticed:.0f} s, {free} MB free"
    finally:
        run("docker", "start", node)
        until(lambda: kubectl("wait", "--for=condition=Ready", f"node/{node}", "--timeout=5s"), "the node to come back", 120)
        kubectl("taint", "node", node, "node.kubernetes.io/out-of-service-", ok=False)


@check("the worker comes back and everything answers again")
def _():
    until(answers, "every part", 180)


if __name__ == "__main__":
    main(stop_at_failure=True)
