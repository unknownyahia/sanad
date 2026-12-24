"""Reference behavior for the pure functions the Go code has to match.

    normalize(spec)                 what the API writes to Git for a developer's spec
    fingerprint(spec)               canonical spec fingerprint
    render(app)                     the exact children of an Application
    rendered_fingerprint(children)  fingerprint of those children
    readiness(...)                  whether one release is Ready, and the reason if not

Regenerate fixtures/expected after an approved change to render():

    python3 contracts/tests/reference.py --write
"""
import copy
import datetime
import fractions
import hashlib
import json
import pathlib
import re
import sys

import yaml

GROUP = "sanad.internal"
RELEASE, FINGERPRINT = f"{GROUP}/release-id", f"{GROUP}/spec-fingerprint"
FIXTURES = pathlib.Path(__file__).resolve().parent.parent / "fixtures"


class InvalidSpec(ValueError):
    """The API answers 422 invalid_spec with this text."""


def _amount(text, units, name):
    match = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)([A-Za-z]*)", text)
    if not match or match[2] not in units:
        raise InvalidSpec(f"{name}: {text!r} is not a valid amount")
    value = fractions.Fraction(match[1]) * units[match[2]]
    if value.denominator != 1 or value < 1:
        raise InvalidSpec(f"{name}: {text!r} is not a whole positive number in the normal form")
    return int(value)


def normalize(spec):
    """Writes every default out and gives each value one spelling, so equal intent means equal bytes."""
    mib = {"": 1, "k": 10**3, "M": 10**6, "G": 10**9, "Ki": 2**10, "Mi": 2**20, "Gi": 2**30}
    mib = {unit: fractions.Fraction(size, 2**20) for unit, size in mib.items()}

    def amounts(block, name):
        return {"cpu": f"{_amount(block['cpu'], {'': 1000, 'm': 1}, name + '.cpu')}m",
                "memory": f"{_amount(block['memory'], mib, name + '.memory')}Mi"}

    scaling = dict(spec.get("scaling", {}))
    mode = scaling.pop("mode", "fixed")
    if mode == "fixed":
        scaling = {"mode": mode, "replicas": 2, **scaling}
        allowed, smallest = {"mode", "replicas"}, scaling["replicas"]
    else:
        scaling = {"mode": mode, "targetCPUUtilization": 65, **scaling}
        allowed, smallest = {"mode", "minReplicas", "maxReplicas", "targetCPUUtilization"}, scaling.get("minReplicas")
    if set(scaling) != allowed:
        raise InvalidSpec(f"scaling: {mode} mode takes {', '.join(sorted(allowed - {'mode'}))}")
    config = spec.get("config", {})
    return {
        "image": spec["image"],
        "port": spec["port"],
        "resources": {part: amounts(spec["resources"][part], f"resources.{part}") for part in ("requests", "limits")},
        "scaling": scaling,
        "health": {"readinessPath": "/ready", "livenessPath": "/health", "startupPath": "/health", **spec.get("health", {})},
        "disruption": {"minAvailable": spec.get("disruption", {}).get("minAvailable", 1 if smallest > 1 else 0)},
        "config": {"nonSecret": dict(config.get("nonSecret", {})),
                   "secretRefs": sorted(config.get("secretRefs", []), key=lambda ref: ref["env"])},
        "exposure": spec.get("exposure", "internal")}


def fingerprint(spec):
    """SHA-256 of the RFC 8785 canonical JSON of the spec without its generated IDs.

    The spec holds only ASCII keys, strings, integers and lists, so sorted compact
    JSON is the canonical form. The v1 prefix names this rule. Change the prefix if
    the rule ever changes.
    """
    spec = copy.deepcopy(spec)
    del spec["release"]["id"], spec["lifecycle"]["id"]
    text = json.dumps(spec, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    return "v1:" + hashlib.sha256(text.encode()).hexdigest()


def rendered_fingerprint(children):
    """The same rule over the rendered children, without the owner UID."""
    children = copy.deepcopy(children)
    for item in children:
        del item["metadata"]["ownerReferences"]
    text = json.dumps(children, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    return "v1:" + hashlib.sha256(text.encode()).hexdigest()


def render(app):
    """Children for an Active app. A Decommissioned app has none."""
    spec, name, namespace = app["spec"], app["metadata"]["name"], app["metadata"]["namespace"]
    if spec["lifecycle"]["state"] != "Active":
        return []
    # The lifecycle is part of the selector, so a reused name never selects old Pods.
    selector = {f"{GROUP}/app": name, f"{GROUP}/lifecycle": spec["lifecycle"]["id"]}
    labels = {**selector, "app.kubernetes.io/name": name,
              "app.kubernetes.io/managed-by": "platform-application-controller"}
    owner = {"apiVersion": f"{GROUP}/v1alpha1", "kind": "Application", "name": name,
             "uid": app["metadata"].get("uid", "SET-FROM-LIVE-OBJECT"),
             "controller": True, "blockOwnerDeletion": True}

    def child(api, kind, body):
        return {"apiVersion": api, "kind": kind,
                "metadata": {"name": name, "namespace": namespace, "labels": labels, "ownerReferences": [owner]},
                "spec": body}

    def probe(path, period, failures):
        return {"httpGet": {"path": path, "port": "http"}, "periodSeconds": period,
                "timeoutSeconds": 2, "failureThreshold": failures}

    env = [{"name": k, "value": v} for k, v in sorted(spec["config"]["nonSecret"].items())]
    env += [{"name": r["env"], "valueFrom": {"secretKeyRef": {"name": r["secret"], "key": r["key"]}}}
            for r in sorted(spec["config"]["secretRefs"], key=lambda r: r["env"])]
    deployment = {
        "revisionHistoryLimit": 5,
        "progressDeadlineSeconds": 300,
        "strategy": {"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 1, "maxUnavailable": 0}},
        "selector": {"matchLabels": selector},
        "template": {
            "metadata": {"labels": labels,
                         "annotations": {RELEASE: spec["release"]["id"], FINGERPRINT: fingerprint(spec)}},
            "spec": {
                "automountServiceAccountToken": False,
                "enableServiceLinks": False,
                "securityContext": {"runAsNonRoot": True, "seccompProfile": {"type": "RuntimeDefault"}},
                "topologySpreadConstraints": [{
                    "maxSkew": 1, "topologyKey": "kubernetes.io/hostname", "whenUnsatisfiable": "ScheduleAnyway",
                    "labelSelector": {"matchLabels": selector}}],
                "containers": [{
                    "name": "app",
                    "image": spec["image"],
                    "imagePullPolicy": "IfNotPresent",
                    "ports": [{"name": "http", "containerPort": spec["port"], "protocol": "TCP"}],
                    "env": env,
                    "resources": spec["resources"],
                    "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                        "capabilities": {"drop": ["ALL"]}},
                    "startupProbe": probe(spec["health"]["startupPath"], 2, 30),
                    "readinessProbe": probe(spec["health"]["readinessPath"], 5, 3),
                    "livenessProbe": probe(spec["health"]["livenessPath"], 10, 3)}]}}}
    scaling = spec["scaling"]
    if scaling["mode"] == "fixed":
        deployment["replicas"] = scaling["replicas"]
    children = [
        child("apps/v1", "Deployment", deployment),
        child("v1", "Service", {"type": "ClusterIP", "selector": selector,
                                "ports": [{"name": "http", "port": 80, "targetPort": "http", "protocol": "TCP"}]}),
        child("policy/v1", "PodDisruptionBudget", {"minAvailable": spec["disruption"]["minAvailable"],
                                                   "selector": {"matchLabels": selector}})]
    if scaling["mode"] == "auto":
        children.append(child("autoscaling/v2", "HorizontalPodAutoscaler", {
            "scaleTargetRef": {"apiVersion": "apps/v1", "kind": "Deployment", "name": name},
            "minReplicas": scaling["minReplicas"], "maxReplicas": scaling["maxReplicas"],
            "metrics": [{"type": "Resource", "resource": {
                "name": "cpu", "target": {"type": "Utilization",
                                          "averageUtilization": scaling["targetCPUUtilization"]}}}]}))
    return children


def readiness(release, argo, app, deployment, replica_sets, pods, now, fresh_for=30):
    """Returns ("ready", "") or (state, what is missing).

    release: {lifecycle_id, release_id, fingerprint, revisions}, where revisions holds the
    merge commit and the protected descendants that still contain this release.
    """
    status = argo.get("status", {})
    reconciled = datetime.datetime.fromisoformat(status.get("reconciledAt", "1970-01-01T00:00:00+00:00").replace("Z", "+00:00"))
    if (now - reconciled).total_seconds() > fresh_for:
        return "unknown", "the Argo CD observation is too old"
    # Judge this app's own entry. The overall phase also covers the tenant's other apps.
    entry = next((r for r in status.get("resources", []) if r["kind"] == "Application"
                  and r.get("group") == GROUP and r["name"] == app["metadata"]["name"]), None)
    if not entry or entry["status"] != "Synced" or status["sync"]["revision"] not in release["revisions"]:
        return "syncing", "this app is not synced at an approved revision"

    spec, seen = app["spec"], app.get("status", {})
    if (spec["lifecycle"]["id"], spec["release"]["id"], fingerprint(spec)) != (
            release["lifecycle_id"], release["release_id"], release["fingerprint"]):
        return "syncing", "the live spec is another release"
    if (seen.get("observedGeneration"), seen.get("release", {}).get("id")) != (
            app["metadata"]["generation"], release["release_id"]):
        return "progressing", "the controller has not applied this generation"

    want = {RELEASE: release["release_id"], FINGERPRINT: release["fingerprint"]}

    def carries(obj):
        notes = obj["metadata"].get("annotations", {})
        return all(notes.get(k) == v for k, v in want.items())

    def owned_by(obj, uid):
        return any(o.get("controller") and o["uid"] == uid for o in obj["metadata"].get("ownerReferences", []))

    if not deployment or not owned_by(deployment, app["metadata"]["uid"]) or not carries(deployment["spec"]["template"]):
        return "progressing", "the Deployment does not carry this release"
    d, counts = deployment["spec"]["replicas"], deployment.get("status", {})
    if counts.get("observedGeneration", 0) < deployment["metadata"]["generation"]:
        return "progressing", "the Deployment controller is behind"
    # A new Deployment without a count starts with one replica, until the autoscaler has seen it.
    least = spec["scaling"].get("minReplicas", 0)
    if d < least:
        return "progressing", f"the autoscaler has not reached the minimum, {d} of {least} wanted"
    # Kubernetes calls this a complete Deployment: all updated, all available, no old replica left.
    if not (counts.get("updatedReplicas", 0) == counts.get("replicas", 0) == counts.get("availableReplicas", 0) == d):
        return "progressing", (f"{counts.get('updatedReplicas', 0)} updated, {counts.get('availableReplicas', 0)} available, "
                               f"{counts.get('replicas', 0)} total, {d} wanted")
    current = [r for r in replica_sets if owned_by(r, deployment["metadata"]["uid"]) and carries(r["spec"]["template"])
               and r["spec"]["replicas"] > 0]
    if len(current) != 1:
        return "progressing", "no single ReplicaSet runs this release"
    mine = [p for p in pods if owned_by(p, current[0]["metadata"]["uid"]) and carries(p)
            and not p["metadata"].get("deletionTimestamp")
            and any(c["type"] == "Ready" and c["status"] == "True" for c in p.get("status", {}).get("conditions", []))]
    if len(mine) < d:
        return "progressing", f"{len(mine)} of {d} Pods prove this release"
    return "ready", ""


def load(name):
    return yaml.safe_load((FIXTURES / f"{name}.yaml").read_text())


def names():
    return sorted(p.stem for p in FIXTURES.glob("*.yaml"))


def expected_text(name):
    return ("# Generated by contracts/tests/reference.py from fixtures/" + name + ".yaml.\n"
            "# ownerReferences.uid is the live Application's UID.\n"
            + yaml.dump_all(render(load(name)), sort_keys=False, width=120, Dumper=_Plain))


class _Plain(yaml.SafeDumper):
    def ignore_aliases(self, _):
        return True


if __name__ == "__main__":
    for fixture in names():
        path = FIXTURES / "expected" / f"{fixture}.yaml"
        if "--write" in sys.argv:
            path.parent.mkdir(exist_ok=True)
            path.write_text(expected_text(fixture))
        print(f"{fixture:14} {load(fixture)['spec']['release']['id']}  {fingerprint(load(fixture)['spec'])}  "
              + ("matches" if path.exists() and path.read_text() == expected_text(fixture) else "DIFFERS"))
