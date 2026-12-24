#!/usr/bin/env python3
"""M0-02: the cluster, the test service and the contract tests.

    tests/m0/m0_02_cluster.py            on the lab as it is
    tests/m0/m0_02_cluster.py --fresh    delete the lab and create it again first

Builds the test service, pushes both versions, deploys version a with the manifests of
fixtures/expected/a-first.yaml and asks it through its Service. The contract tests run at
the same time, in their own namespaces.
"""
import concurrent.futures
import json
import subprocess
import sys

import yaml

import lib
from lib import ROOT, check, evidence, kubectl, lock, objects, run, until

FRESH = sys.argv[1:] == ["--fresh"]
if FRESH:
    sys.argv[1:] = []
SPACE, APP = "m0-02", "payments-demo"
digests = {}


@check("a new lab starts from nothing" if FRESH else "the lab is running")
def _():
    if FRESH:
        out = run("make", "down") + run("make", "lab", timeout=1500)
        evidence("make-lab.log").write_text(out + "\n")
    nodes = objects("nodes")
    ready = [n for n in nodes for c in n["status"]["conditions"] if c["type"] == "Ready" and c["status"] == "True"]
    assert len(ready) == len(nodes) == 4, [n["metadata"]["name"] for n in nodes]
    return ", ".join(sorted({n["status"]["nodeInfo"]["kubeletVersion"] for n in nodes}))


@check("both versions of the test service are built and pushed")
def _():
    run("make", "fixture")
    for version in "ab":
        name = f"localhost:5001/approved/fixture:{version}"
        run("docker", "push", "-q", name)
        digests[version] = run("docker", "buildx", "imagetools", "inspect", name, "--format", "{{.Manifest.Digest}}")
    evidence("digests.json").write_text(json.dumps(digests, indent=1) + "\n")
    fixed = {version: digest for (kind, _), (version, digest) in lock().items() if kind == "fixture"}
    assert digests == fixed, f"versions.lock has {fixed}"
    return ", ".join(f"{v} {d[:19]}" for v, d in digests.items())


def service():
    """Deploys version a and requests / through the Service, from every worker."""
    docs = list(yaml.safe_load_all((ROOT / "contracts/fixtures/expected/a-first.yaml").read_text()))
    for doc in docs:
        doc["metadata"]["namespace"] = SPACE
        del doc["metadata"]["ownerReferences"]                              # there is no Application yet
    container = docs[0]["spec"]["template"]["spec"]["containers"][0]
    container["image"] = f"localhost:5001/approved/fixture@{digests['a']}"
    space = {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": SPACE, "labels": {"pod-security.kubernetes.io/enforce": "restricted"}}}
    text = yaml.safe_dump_all([space, *docs])
    evidence("manifests.yaml").write_text(text)
    kubectl("delete", "namespace", SPACE, "--ignore-not-found", "--timeout=90s")
    kubectl("apply", "-f", "-", stdin=text)
    kubectl("-n", SPACE, "rollout", "status", f"deployment/{APP}", "--timeout=180s", timeout=200)
    address = kubectl("-n", SPACE, "get", "service", APP, "-o", "jsonpath={.spec.clusterIP}")
    answers = []

    def ask(node):
        answers.append(json.loads(run("docker", "exec", node, "curl", "-s", "-m", "5", f"http://{address}/")))
        return answers[-1]["version"] == "a"
    for node in ("sanad-worker", "sanad-worker2", "sanad-worker3"):
        until(lambda: ask(node), f"an answer on {node}", 30)
    until(lambda: ask("sanad-worker") and len({a["pod"] for a in answers}) == 3, "all three Pods to answer", 30, 0.05)
    evidence("answers.json").write_text(json.dumps(answers, indent=1) + "\n")
    assert all(a["version"] == "a" for a in answers), answers
    return f"{len(answers)} requests to http://{address}/, answered by {len({a['pod'] for a in answers})} Pods"


def contracts():
    out = subprocess.run(["make", "check-cluster"], cwd=ROOT, capture_output=True, text=True)
    evidence("check-cluster.txt").write_text(out.stdout + out.stderr)
    return out


together = concurrent.futures.ThreadPoolExecutor()


@check('the service answers with "version":"a" through its Service')
def _():
    lib.running = together.submit(contracts)
    return service()


@check("make check-cluster: every contract test passes")
def _():
    out = lib.running.result()
    print("      " + "\n      ".join(out.stdout.splitlines()[1:]))
    assert out.returncode == 0 and "\nskip" not in out.stdout, out.stdout.splitlines()[-1]
    return out.stdout.splitlines()[-1]


if __name__ == "__main__":
    lib.main(stop_at_failure=True)
