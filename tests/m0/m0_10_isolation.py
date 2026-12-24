#!/usr/bin/env python3
"""M0-10: network, quota and Pod security in two tenant namespaces.

Applies tenant.yaml twice, without its Argo CD objects, and starts the test service and a
client Pod in each namespace. A third client runs in a namespace without any rules. It has
to reach every address that the tenants must not reach. Otherwise a refusal could simply
mean that nobody answers there.
"""
import concurrent.futures
import copy
import json
import re
import shlex

import yaml

import lib
from lib import ROOT, check, evidence, kubectl, lock, objects, run, until

TENANTS, OPEN = ("m010-a", "m010-b"), "m010-open"
MERGE_SERVICE = "system:serviceaccount:platform-system:merge-service"
LAB = {}
pool = concurrent.futures.ThreadPoolExecutor(16)


def pushed(name):
    run("docker", "push", "-q", name)
    return name.rsplit(":", 1)[0] + "@" + run("docker", "buildx", "imagetools", "inspect", name, "--format", "{{.Manifest.Digest}}")


def approve(value, *images):
    """What the merge service does after a signature check. M0-09 tests that part."""
    kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "--as", MERGE_SERVICE,
            "-p", json.dumps({"data": {i.split("sha256:")[1]: value for i in images}}))


def client(ns, name="client", cpu="50m", memory="128Mi"):
    """Sixteen requests at once need the memory: with 16 MB the kernel killed them, which looks like a refusal."""
    return {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "namespace": ns},
            "spec": {"automountServiceAccountToken": False, "terminationGracePeriodSeconds": 0,
                     "securityContext": {"runAsNonRoot": True, "runAsUser": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
                     "containers": [{"name": "client", "image": LAB["client"], "command": ["sleep", "86400"],
                                     "resources": {"requests": {"cpu": cpu, "memory": memory}, "limits": {"cpu": cpu, "memory": memory}},
                                     "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}}}]}}


def service(ns):
    """Release A of the test service, as the controller will write it."""
    docs = list(yaml.safe_load_all((ROOT / "contracts/fixtures/expected/a-first.yaml").read_text()))
    for doc in docs:
        doc["metadata"]["namespace"] = ns
        del doc["metadata"]["ownerReferences"]
    docs[0]["spec"]["template"]["spec"]["containers"][0]["image"] = LAB["service"]
    return docs


def apply(*docs):
    return kubectl("apply", "-f", "-", stdin=yaml.safe_dump_all(docs))


@check("setup: two tenants from tenant.yaml, and a namespace without rules")
def _():
    kubectl("delete", "namespace", *TENANTS, OPEN, "--ignore-not-found", "--timeout=120s")
    version, digest = lock()["image", "busybox"]
    run("docker", "pull", "-q", f"busybox:{version}@{digest}")
    run("docker", "tag", f"busybox@{digest}", f"localhost:5001/approved/client:{version}")
    run("make", "fixture")
    LAB["client"], LAB["service"] = pushed(f"localhost:5001/approved/client:{version}"), pushed("localhost:5001/approved/fixture:a")
    approve("approved", LAB["client"], LAB["service"])
    for ns in TENANTS:
        docs = [d for d in yaml.safe_load_all((ROOT / "deploy/base/tenant.yaml").read_text().replace("TENANT", ns)) if d]
        apply(*(d for d in docs if d["kind"] == "Namespace" or d["metadata"].get("namespace") == ns))
    apply({"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": OPEN}})
    until(lambda: apply(*(client(ns) for ns in (*TENANTS, OPEN))), "admission to know the images", 60)
    for ns in (*TENANTS, OPEN):
        apply(*service(ns))
    for ns in (*TENANTS, OPEN):
        kubectl("-n", ns, "rollout", "status", "deployment/payments-demo", "--timeout=180s")
        kubectl("-n", ns, "wait", "--for=condition=Ready", "pod/client", "--timeout=120s")
    pods = {ns: [p for p in objects("pods", "-n", ns) if p["metadata"]["name"] != "client"] for ns in (*TENANTS, OPEN)}
    LAB["pods"] = {ns: [p["status"]["podIP"] for p in found] for ns, found in pods.items()}
    LAB["address"] = {ns: kubectl("-n", ns, "get", "service", "payments-demo", "-o", "jsonpath={.spec.clusterIP}") for ns in (*TENANTS, OPEN)}
    LAB["nodes"] = {n["metadata"]["name"]: next(a["address"] for a in n["status"]["addresses"] if a["type"] == "InternalIP") for n in objects("nodes")}
    where = {ns: len({p["spec"]["nodeName"] for p in found}) for ns, found in pods.items()}
    return f"3 Pods in each namespace, on {where} nodes"


# --- network -----------------------------------------------------------------
def get(address):
    return f"wget -q -T 4 -O - http://{address}"


def connect(host, port):
    return f"nc -v -z -w 4 {host} {port}"


def ask(name, server=""):
    return f"nslookup -timeout=3 -retry=1 {name} {server}"


def own(ns):
    yield "its own service, by name", get("payments-demo/")
    yield "its own service, by address", get(LAB["address"][ns] + "/")
    for ip in LAB["pods"][ns]:
        yield f"its own Pod {ip}", get(f"{ip}:8080/")
    yield "the cluster's DNS, for a name in the cluster", ask("kubernetes.default.svc.cluster.local")
    yield "the cluster's DNS, for a name on the internet", ask("example.com")


def other(ns):
    """Another tenant's namespace."""
    yield f"the service of {ns}, by name", get(f"payments-demo.{ns}/")
    yield f"the service of {ns}, by address", get(LAB["address"][ns] + "/")
    for ip in LAB["pods"][ns]:
        yield f"a Pod of {ns}, {ip}", get(f"{ip}:8080/")


def outside():
    """What a tenant must not reach, and the client without rules must."""
    yield "the internet, by address", connect("1.1.1.1", 80)
    yield "the internet, by name", get("example.com/")
    yield "the internet, port 443", connect("1.1.1.1", 443)
    yield "a DNS server on the internet", ask("example.com", "1.1.1.1")
    yield "the Kubernetes API, by name", connect("kubernetes.default", 443)
    for name, ip in LAB["nodes"].items():
        yield f"the kubelet of {name}", connect(ip, 10250)
    yield "the API server's own port", connect(LAB["nodes"]["sanad-control-plane"], 6443)
    yield "the metrics port of the cluster's DNS", connect("kube-dns.kube-system", 9153)
    yield "the forge", get("sanad-forge:3000/api/healthz")
    yield "the database", connect("sanad-database", 5432)
    yield "the registry", get("sanad-registry:5000/v2/")
    yield "the sign-in service", connect("sanad-keycloak", 8080)


TRY = """try() { began=$(date +%s); said=$(sh -c "$2" 2>&1); code=$?
  echo "$1 $code $(($(date +%s) - began)) $(echo "$said" | tr -s '\\n\\t ' ' ' | cut -c1-200)"; }
"""


def attempts(ns, targets):
    """Sends all requests of one client at the same time."""
    targets = list(targets)
    script = TRY + "".join(f"try {n} {shlex.quote(command)} &\n" for n, (_, command) in enumerate(targets)) + "wait\n"
    answers = {}
    for line in kubectl("-n", ns, "exec", "client", "--", "sh", "-c", script).splitlines():
        n, code, seconds, *said = line.split(" ", 3)
        answers[int(n)] = {"reached": code == "0", "seconds": int(seconds), "answer": "".join(said).strip()}
    # A request that never ran is no refusal.
    assert sorted(answers) == list(range(len(targets))), f"{ns} did not try everything: {answers}"
    found = [{"from": ns, "to": what, "command": command, **answers[n]} for n, (what, command) in enumerate(targets)]
    LAB.setdefault("requests", []).extend(found)
    evidence("requests.json").write_text(json.dumps(LAB["requests"], indent=1) + "\n")
    for f in found:
        print(f"      {f['from']:<9} -> {f['to']:<44} {'reached' if f['reached'] else 'refused'} after {f['seconds']} s  {f['answer'][:80]}")
    return found


@check("inside a tenant, requests to its own service, its own Pods and DNS succeed")
def _():
    found = [f for ns in TENANTS for f in attempts(ns, own(ns))]
    assert all(f["reached"] for f in found), [f["to"] for f in found if not f["reached"]]
    return f"{len(found)} requests"


def all_refused(found):
    """Calico drops the packets, so the client sees a timeout. Any other answer has another cause, for example a name that is unknown."""
    wrong = [(f["from"], f["to"], f["answer"]) for f in found if f["reached"] or not re.search("timed out|timeout", f["answer"])]
    assert not wrong, wrong


@check("the client without rules reaches everything that a tenant must not reach, except the tenants")
def _():
    found = attempts(OPEN, [*own(OPEN), *outside()])
    assert all(f["reached"] for f in found), [f["to"] for f in found if not f["reached"]]
    into = attempts(OPEN, [*other(TENANTS[0]), *other(TENANTS[1])])
    all_refused(into)
    return f"{len(found)} reached, {len(into)} into the tenants refused"


@check("a tenant reaches neither the other tenant nor the internet, the cluster or the platform's services")
def _():
    found = [f for ns, them in (TENANTS, TENANTS[::-1]) for f in attempts(ns, [*other(them), *other(OPEN), *outside()])]
    all_refused(found)
    return f"{len(found)} requests refused"


# --- quota and Pod security ---------------------------------------------------
def refusal(obj, *words):
    """Tries to create the object and returns the reason why the API server refused it."""
    out = kubectl("create", "-f", "-", stdin=yaml.safe_dump(obj), ok=False)
    said = " ".join(out.stderr.split())
    LAB.setdefault("refusals", []).append({"object": obj["metadata"], "kind": obj["kind"], "created": out.returncode == 0, "message": said})
    evidence("refusals.json").write_text(json.dumps(LAB["refusals"], indent=1) + "\n")
    assert out.returncode != 0, f"{obj['kind']} {obj['metadata']['name']} was created"
    assert all(re.search(w, said) for w in words), f"unclear message: {said}"
    return re.sub(r'^Error from server \(\w+\): error when creating "STDIN": ', "", said)


def pod(ns, name, change):
    obj = copy.deepcopy(client(ns, name))
    change(obj["spec"], obj["spec"]["containers"][0])
    return obj


@check("a request beyond the quota or the limit of one container is refused with a clear message")
def _():
    ns = TENANTS[0]

    def many(count, resources):
        def change(spec, c):
            spec["containers"] = [{**copy.deepcopy(c), "name": f"c{n}", "resources": {"requests": resources, "limits": resources}} for n in range(count)]
        return change
    cases = {
        "three-cpus": (many(1, {"cpu": "3", "memory": "64Mi"}), "maximum cpu usage per Container is 2, but limit is 3"),
        "three-gigabytes": (many(1, {"cpu": "10m", "memory": "3Gi"}), "maximum memory usage per Container is 2Gi, but limit is 3Gi"),
        "too-much-cpu": (many(3, {"cpu": "1500m", "memory": "64Mi"}), "exceeded quota: tenant-quota", "requests.cpu=4500m", "limited: .*requests.cpu=4"),
        "too-much-memory": (many(4, {"cpu": "10m", "memory": "2Gi"}), "exceeded quota: tenant-quota", "requests.memory=8Gi")}
    for name, (change, *words) in cases.items():
        print(f"      {name:<16} {refusal(pod(ns, name, change), *words)[:230]}")
    kubectl("create", "-f", "-", stdin=yaml.safe_dump(pod(ns, "no-limits", lambda s, c: c.pop("resources"))))
    given = json.loads(kubectl("-n", ns, "get", "pod", "no-limits", "-o", "json"))["spec"]["containers"][0]["resources"]
    assert given == {"limits": {"cpu": "2", "memory": "2Gi"}, "requests": {"cpu": "2", "memory": "2Gi"}}, given
    kubectl("-n", ns, "delete", "pod", "no-limits", "--now", "--wait=true")
    print("      a Pod that names no limits is not refused: it gets the most that one container may have, 2 CPUs and 2 GB, and that counts for the quota")
    left = 30 - len(objects("pods", "-n", ns))
    apply(*(client(ns, f"small-{n}", "1m", "8Mi") for n in range(left)))
    print(f"      the 31st Pod     {refusal(client(ns, 'one-more', '1m', '8Mi'), 'exceeded quota', 'used: pods=30, limited: pods=30')}")
    port = {"selector": {"app": "none"}, "ports": [{"port": 80}]}
    apply(*({"apiVersion": "v1", "kind": "Service", "metadata": {"name": f"small-{n}", "namespace": ns}, "spec": port} for n in range(19)))
    more = {"apiVersion": "v1", "kind": "Service", "metadata": {"name": "one-more", "namespace": ns}, "spec": port}
    print(f"      the 21st Service {refusal(more, 'exceeded quota', 'used: services=20, limited: services=20')}")
    kubectl("-n", ns, "delete", "pod", *(f"small-{n}" for n in range(left)), "--now", "--wait=true")
    return f"{len(cases) + 2} attempts"


@check("a Deployment that needs more than the quota keeps what fits, and says why it has no more")
def _():
    ns = TENANTS[1]
    kubectl("-n", ns, "scale", "deployment/payments-demo", "--replicas=20")
    try:
        def reason():
            found = json.loads(kubectl("-n", ns, "get", "deployment", "payments-demo", "-o", "json"))["status"]
            why = next((c["message"] for c in found.get("conditions", []) if c["type"] == "ReplicaFailure"), "")
            return "exceeded quota" in why and found.get("readyReplicas", 0) >= 15 and (found["readyReplicas"], why)
        ready, why = until(reason, "the reason", 90)
    finally:
        kubectl("-n", ns, "scale", "deployment/payments-demo", "--replicas=3")
    print(f"      {why[:260]}")
    return f"{ready} of 20 Pods run"


UNSAFE = {
    "runs as root": (lambda s, c: s.update(securityContext={"runAsUser": 0, "seccompProfile": {"type": "RuntimeDefault"}}), "runAsNonRoot != true", "runAsUser=0"),
    "mounts a host folder": (lambda s, c: (s.update(volumes=[{"name": "host", "hostPath": {"path": "/"}}]), c.update(volumeMounts=[{"name": "host", "mountPath": "/host"}])), "hostPath"),
    "is privileged": (lambda s, c: c["securityContext"].update(privileged=True, allowPrivilegeEscalation=True), "privileged"),
    "uses the network of the node": (lambda s, c: s.update(hostNetwork=True), "host namespaces"),
    "sees the processes of the node": (lambda s, c: s.update(hostPID=True), "host namespaces"),
    "adds a capability": (lambda s, c: c["securityContext"].update(capabilities={"drop": ["ALL"], "add": ["NET_ADMIN"]}), "NET_ADMIN"),
    "may gain privileges": (lambda s, c: c["securityContext"].update(allowPrivilegeEscalation=True), "allowPrivilegeEscalation != false"),
    "has no seccomp profile": (lambda s, c: s["securityContext"].pop("seccompProfile"), "seccompProfile")}


@check("an unsafe Pod is refused with a clear message")
def _():
    for ns in TENANTS:
        for n, (what, (change, *words)) in enumerate(UNSAFE.items()):
            said = refusal(pod(ns, f"unsafe-{n}", change), 'violates PodSecurity "restricted:latest"', *words)
            if ns == TENANTS[0]:
                print(f"      a Pod that {what:<31} {said.split('restricted:latest', 1)[1].strip(chr(34) + ': ')[:170]}")
    return f"{len(UNSAFE)} kinds in both tenants"


@check("the two namespaces are clean again")
def _():
    approve(None, LAB["client"], LAB["service"])
    kubectl("delete", "namespace", *TENANTS, OPEN, "--timeout=180s")


if __name__ == "__main__":
    lib.main()
