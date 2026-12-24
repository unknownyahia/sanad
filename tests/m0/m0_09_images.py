#!/usr/bin/env python3
"""M0-09: image signatures.

Every run builds new images of the test service, so no signature of an earlier run counts:

    a  version a, signed with the release key       d  signed, and never started while the registry is there
    b  version b, not signed                        e  signed, and first seen while the registry is away
    c  signed, but with another key                 r  signed, and revoked in the middle of a merge
                                                    f  signed, and revoked in the middle of its approval

The Go merge service decides about each one. An approval goes into the recovery ledger and
then into the list that admission reads. The controller of M1 brings the app up, so this
needs `make controller`.
"""
import json
import re
import secrets
import subprocess
import urllib.request
import uuid

import yaml

import forge
import reference as ref
import signing
import test_kubernetes as k8s
from forge import RUN, Tenant, must
from journal import MergeService, database
from lib import CONTEXT, ROOT, check, evidence, kubectl, main, run, until

k8s.CONTEXT = CONTEXT
MEMBERS = {"dana": "write", "mona": "write", "git-worker": "read", "merge-service": "write"}
KEYS, WORK = ROOT / "lab" / "secrets" / "cosign", ROOT / "lab" / "m0" / "images" / RUN
REPOSITORY, SPACE = "localhost:5001/approved/demo", f"m009-{RUN}"
LAB, images = {}, {}


def cosign(*words, ok=True):
    """Runs cosign and keeps what it said."""
    out = run("cosign", *words, ok=False, COSIGN_PASSWORD=LAB["password"])
    with open(evidence("cosign.txt"), "a") as log:
        log.write(f"$ cosign {' '.join(map(str, words))}\n{out.stdout}{out.stderr}(exit {out.returncode})\n\n".replace(str(ROOT) + "/", ""))
    assert out.returncode == 0 or not ok, out.stderr
    return out


def keep(name, text):
    """Stores a secret that only this user can read."""
    file = KEYS / name
    file.touch(mode=0o600)
    file.write_text(text)
    return file


def build(name, version):
    tag = f"{REPOSITORY}:{RUN}-{name}"
    run("docker", "build", "-q", "--label", f"sanad.internal/run={RUN}-{name}", "-t", tag, "-f", "cmd/fixture-service/Dockerfile", f"lab/fixture/{version}")
    run("docker", "push", "-q", tag)
    images[name] = f"{REPOSITORY}@" + run("docker", "buildx", "imagetools", "inspect", tag, "--format", "{{.Manifest.Digest}}")


def digest(name):
    return images[name].split("@sha256:")[1]


@check("setup: images, signatures, ledger, journal, and a tenant in the forge and in the cluster")
def _():
    KEYS.mkdir(parents=True, exist_ok=True, mode=0o700)
    WORK.mkdir(parents=True)
    LAB["password"] = (KEYS / "password").read_text().strip() if (KEYS / "password").exists() else keep("password", secrets.token_hex(20)).read_text()
    for name in ("release", "other"):
        if not (KEYS / f"{name}.key").exists():
            cosign("generate-key-pair", "--output-key-prefix", KEYS / name)
    run("make", "fixture")
    for name, version in dict(a="a", b="b", c="b", d="a", e="a", f="a", r="a").items():
        build(name, version)
    assert len(set(images.values())) == 7
    cosign("signing-config", "create", "--out", WORK / "signing-config.json")
    for name in "acdefr":
        by = ("--yes", "--key", KEYS / ("other.key" if name == "c" else "release.key"), "--signing-config", WORK / "signing-config.json")
        cosign("sign", *by, images[name])
        cosign("attest", *by, "--type", signing.TYPE, "--predicate", signing.provenance(), images[name])      # M3 asks for it as well

    MergeService.build()
    numbers = forge.accounts(*MEMBERS)
    j, t = database("m009"), Tenant(SPACE, MEMBERS)
    LAB.update(journal=j, tenant=t, dana=j.person("dana", numbers["dana"]))
    t.id = j.tenant(t, developer=[LAB["dana"]], maintainer=[j.person("mona", numbers["mona"])])
    LAB["service"], LAB["ledger"] = MergeService(j, WORK / "merge-service", tenants=t.name), j.ledger
    forge.save("images.json", images)
    return f"{len(images)} images"


def request(app, name):
    """A request for an app with this image, whose proposal a maintainer has approved."""
    j, t = LAB["journal"], LAB["tenant"]
    operation = j.accept(t.id, app, LAB["dana"], image=digest(name))
    number, head = j.prepare(t, operation)
    until(lambda: t.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.05)
    must(t.review("mona", number))
    return {"operation": operation, "number": number, "app": app}


def state(asked):
    return LAB["journal"].result(asked["operation"]), LAB["journal"].state(asked["operation"])["reason"]


def on_main():
    LAB["tenant"].fetch()
    return LAB["tenant"].local.git("ls-tree", "-r", "--name-only", "main").split()


def in_ledger():
    """The ledger's decisions about these images, read with the reference code."""
    LAB["ledger"].refresh()
    found = LAB["ledger"].image_decisions()
    return {name: found[digest(name)] for name in images if digest(name) in found}


def in_list():
    """The decisions that admission reads."""
    found = json.loads(kubectl("get", "configmap", "image-decisions", "-n", "platform-system", "-o", "json")).get("data") or {}
    return {name: found[digest(name)] for name in images if digest(name) in found}


@check("cosign accepts only the image that the release key signed")
def _():
    said = {}
    for name in "abc":
        out = cosign("verify", "--key", KEYS / "release.pub", "--rekor-threshold=0", images[name], ok=False)
        # The message has a line for each signature, because c is signed and has a provenance.
        said[name] = "verified" if out.returncode == 0 else f"exit {out.returncode}, {out.stderr.split('error during command execution: ')[-1].strip()[:60]}"
    assert said["a"] == "verified" and "no signatures" in said["b"] and "no matching" in said["c"], said
    return "; ".join(f"{name}: {text}" for name, text in said.items())


@check("in a proposal: the signed image merges, and the unsigned one and the one with another key end as Failed")
def _():
    asked = {name: request(app, name) for name, app in {"a": "web", "b": "unsigned", "c": "foreign"}.items()}
    LAB["service"].once()
    now = {name: state(r) for name, r in asked.items()}
    assert now == {"a": ("merged", None), "b": ("Failed", "policy_blocked"), "c": ("Failed", "policy_blocked")}, now
    LAB["service"].once()
    assert [LAB["tenant"].proposal(asked[name]["number"])["state"] for name in "bc"] == ["closed", "closed"]
    assert on_main() == ["apps/README.md", "apps/web.yaml"], on_main()
    assert in_ledger() == in_list() == {"a": "approved"}, (in_ledger(), in_list())
    return "only a is in the ledger and in the list"


@check("a crash between the ledger and the list: nothing merges, and the next look repairs it")
def _():
    asked = request("spare", "d")
    LAB["service"].once(crash=True, pause="before-list")
    assert in_ledger()["d"] == "approved" and "d" not in in_list() and state(asked)[0] == "AwaitingApproval", state(asked)
    until(lambda: LAB["service"].once() and state(asked)[0] == "merged", "the merge", 30, 0.2)
    assert in_list()["d"] == "approved"


def revoke(name):
    """What the operator does: the ledger first, then the list."""
    LAB["ledger"].record_image(digest(name), "revoked", reason="test")
    k8s.kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p",
                json.dumps({"data": {digest(name): "revoked"}}), user=k8s.MERGE)


@check("an image that is revoked while the service holds the claim does not merge")
def _():
    asked = request("revoked", "r")
    LAB["service"].once(lambda: revoke("r"), pause="after-claim")
    first = state(asked)
    LAB["service"].once()
    assert (first, state(asked)) == (("AwaitingApproval", "image_revoked"), ("Failed", "image_revoked")), (first, state(asked))
    assert "apps/revoked.yaml" not in on_main() and in_ledger()["r"] == in_list()["r"] == "revoked"


@check("a revocation while the service writes the approval into the list is not overwritten")
def _():
    asked = request("crossed", "f")
    LAB["service"].once(lambda: revoke("f"), pause="before-list")
    assert in_ledger()["f"] == in_list()["f"] == "revoked", (in_ledger(), in_list())
    assert state(asked) == ("Failed", "image_revoked") and "apps/crossed.yaml" not in on_main(), state(asked)


# --- in the cluster -----------------------------------------------------------
def get_page(target):
    """GET / of the service, through the kubelet, because no address outside the tenant may reach it."""
    with subprocess.Popen(["kubectl", "--context", CONTEXT, "-n", SPACE, "port-forward", target, ":80"], stdout=subprocess.PIPE, text=True) as forward:
        try:
            port = re.search(r"127\.0\.0\.1:(\d+)", forward.stdout.readline())[1]
            return json.load(urllib.request.urlopen(f"http://127.0.0.1:{port}/", timeout=10))
        finally:
            forward.terminate()


def pods(prefix):
    found = json.loads(kubectl("get", "pods", "-n", SPACE, "-o", "json"))["items"]
    return [p for p in found if p["metadata"]["name"].startswith(prefix) and not p["metadata"].get("deletionTimestamp")]


def by_hand(name, image):
    """A Pod as an administrator could make it, past Git and the controller."""
    made = next(d for d in ref.render(LAB["live"]) if d["kind"] == "Deployment")["spec"]["template"]["spec"]
    made = json.loads(json.dumps({"containers": made["containers"], "securityContext": made["securityContext"]}))
    made["containers"][0]["image"] = image
    return {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "namespace": SPACE}, "spec": made}


def synced(app):
    """What Argo CD does with an app on main. Returns when all Pods of the new release are ready."""
    LAB["live"] = k8s.until(lambda: k8s.apply(app, user=k8s.SYNC.format(SPACE)), "admission to know the app and the image", 60)

    def ready():
        now = json.loads(kubectl("get", "applications.sanad.internal", app["metadata"]["name"], "-n", SPACE, "-o", "json"))
        return any(c["type"] == "Ready" and c["status"] == "True" and c["observedGeneration"] == now["metadata"]["generation"] for c in now["status"]["conditions"])
    until(ready, "the controller to bring it up", 180, 0.5)


@check("version a runs: what was merged is admitted, and its Pods start on three nodes")
def _():
    app = yaml.safe_load(LAB["tenant"].local.git("show", "main:apps/web.yaml"))
    synced(app)
    page, nodes = get_page("service/web"), {p["spec"]["nodeName"] for p in pods("web-")}
    assert page["version"] == "a" and len(nodes) == 3, (page, nodes)
    return f"it answers {page}"


@check("b, c and the revoked image are refused as a Pod made by hand, and as an Application")
def _():
    k8s.kubectl("create", "--dry-run=server", "-f", "-", stdin=by_hand("good", images["a"]))        # a would be accepted
    for name, words in {"b": "not approved", "c": "not approved", "r": "revoked"}.items():
        said = k8s.refused(lambda: k8s.kubectl("create", "-f", "-", stdin=by_hand(f"by-hand-{name}", images[name])),
                           "pod-image.sanad.internal", "every image digest must be approved, and not revoked")
        print(f"      Pod with {name}: {said.split('denied request: ')[-1][:170]}")
        spec = {**LAB["live"]["spec"], "image": images[name], "release": {"id": f"rel-{uuid.uuid4()}", "strategy": "rolling"}}
        changed = {k: LAB["live"][k] for k in ("apiVersion", "kind")} | {"metadata": {"name": "web", "namespace": SPACE}, "spec": spec}
        said = k8s.refused(lambda: k8s.apply(changed, user=k8s.SYNC.format(SPACE)), "application-image.sanad.internal", words)
        print(f"      Application with {name}: {said.split('denied request: ')[-1][:170]}")
    assert not pods("by-hand")


def registry_answers():
    try:
        return urllib.request.urlopen("http://127.0.0.1:5001/v2/", timeout=2).status == 200
    except OSError:
        return False


@check("while the registry is down: approved images start from the cache, new ones wait, and nothing else is held up")
def _():
    late, known = request("late", "e"), request("second", "a")
    run("docker", "stop", "sanad-registry")
    try:
        assert not registry_answers()
        before = {p["metadata"]["name"] for p in pods("web-")}
        more = {**LAB["live"]["spec"], "scaling": {"mode": "fixed", "replicas": 6}, "release": {"id": f"rel-{uuid.uuid4()}", "strategy": "rolling"}}
        synced({k: LAB["live"][k] for k in ("apiVersion", "kind")} | {"metadata": {"name": "web", "namespace": SPACE}, "spec": more})
        ready = sum(k8s.is_ready(p) for p in pods("web-") if p["metadata"]["name"] not in before)
        k8s.kubectl("create", "-f", "-", stdin=by_hand("spare", images["d"]))                     # approved, but in no cache
        until(lambda: pods("spare")[0]["status"]["containerStatuses"][0]["state"]["waiting"]["reason"] in ("ErrImagePull", "ImagePullBackOff"),
              "the Pod with an image that no node has to fail", 60, 0.5)
        LAB["service"].once()
        during = state(late)[0], state(known)[0]
    finally:
        run("docker", "start", "sanad-registry")
        until(registry_answers, "the registry", 60, 0.3)
    assert ready == 6 and during == ("AwaitingApproval", "merged") and "e" not in in_ledger(), (ready, during)
    until(lambda: LAB["service"].once() and state(late)[0] == "merged", "the merge", 30, 0.2)
    assert in_list()["e"] == "approved"
    kubectl("wait", "--for=condition=Ready", "pod/spare", "-n", SPACE, "--timeout=180s")
    return "6 new Pods started from the cache; the undecided image was approved once the registry was back"


@check("the ledger and the list agree, and the namespace is gone again")
def _():
    want = {"a": "approved", "d": "approved", "e": "approved", "f": "revoked", "r": "revoked"}
    found = in_ledger(), in_list()
    evidence("ledger.txt").write_text(run("git", "-C", LAB["journal"].store / "ledger.git", "log", "-p", "--reverse", "main") + "\n")
    kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p", json.dumps({"data": {digest(n): None for n in images}}))
    kubectl("delete", "namespace", SPACE, "--timeout=180s")
    assert found == (want, want), found
    return ", ".join(f"{name} {what}" for name, what in want.items())


if __name__ == "__main__":
    main()
