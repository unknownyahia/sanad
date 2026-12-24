#!/usr/bin/env python3
"""Package 3.1: an image is checked, copied to the recovery store, approved, and revoked.

    tests/m3/m3_01_images.py         # about six minutes

Needs the lab, its services and `make controller`. The checks run the platform's processes on
this computer. Their images are new, so nobody has decided about them. The recovery store is
a local folder here. The Go tests of the package images use a real one, with IMAGE_STORE.
"""
import base64
import hashlib
import json
import threading
import time

from common import Requests, events, lab, revoke, said
import forge
import journal as journals
import signing
from images import MANIFEST, Image, call, upload
from lib import check, evidence, kubectl, main, run, until

IMAGES = {}


def image(name, **more):
    IMAGES[name] = Image(name, like="a", **more)
    return IMAGES[name]


def folder():
    return platform.journal.recovery() / "images"


def ledger(picture):
    """What the ledger has about an image, or None."""
    book = platform.journal.ledger
    book.refresh()
    return book.read(f"images/{picture.digest}.json")


def listed(picture):
    return (json.loads(kubectl("get", "configmap", "image-decisions", "-n", "platform-system", "-o", "json")).get("data") or {}).get(picture.digest)


def parts(picture):
    """Every part that the image needs, by walking from its digest. Each has to have the right content."""
    def read(digest):
        text = (folder() / "blobs" / "sha256" / digest).read_bytes()
        assert hashlib.sha256(text).hexdigest() == digest, f"{digest} has another content"
        return text
    manifest = json.loads(read(picture.digest))
    needed = [picture.digest, *(p["digest"].split(":")[1] for p in (manifest["config"], *manifest["layers"]))]
    [read(digest) for digest in needed]
    attached = []
    for file in (folder() / "blobs" / "sha256").iterdir():
        if file.stat().st_size < 100_000 and file.name not in needed:
            text = read(file.name)
            if text.startswith(b"{") and (json.loads(text).get("subject") or {}).get("digest") == f"sha256:{picture.digest}":
                attached.append(json.loads(text)["annotations"]["dev.sigstore.bundle.predicateType"])
    return needed, sorted(attached)


def copied(picture):
    return (folder() / f"{picture.digest}.json").exists()


@check("a new image is checked, copied and approved before its first release merges")
def _():
    global platform, alpha, beta, dana, mona, copy
    lab.build("sanad")
    platform = lab.Platform("m3_01")
    alpha, beta = platform.tenant("im-alpha"), platform.tenant("im-beta")
    platform.start()
    dana, mona = (lab.Terminal(name, platform.data, alpha.name) for name in ("dana", "mona"))
    dana.login(), mona.login()
    first = image("first")
    operation = alpha.create("shop", first, replicas=3)
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    needed, attached = parts(first)
    assert attached == ["https://sigstore.dev/cosign/sign/v1", signing.TYPE], attached
    assert ledger(first) == {"state": "approved", "image": first.reference, "signer": "release.pub", "builder": signing.BUILDER} and listed(first) == "approved", ledger(first)
    log = [e for e in platform.merge_service.entries() if e.get("image") == first.reference or e.get("operation") == operation]
    order = [e["msg"] for e in log if e["msg"] in ("copied an image to the recovery store", "approved an image", "merged")]
    assert order == ["copied an image to the recovery store", "approved an image", "merged"], order
    return f"{len(needed)} parts, the signature and the provenance"


@check("the copy brings the image back into an empty repository, with its signature and its provenance, and it runs")
def _():
    first = IMAGES["first"]
    layout = platform.data / "layout"                   # as the documentation of the package images describes it
    layout.mkdir()
    (layout / "oci-layout").write_text('{"imageLayoutVersion": "1.0.0"}')
    (layout / "index.json").write_text((folder() / f"{first.digest}.json").read_text())
    (layout / "blobs").symlink_to(folder() / "blobs")
    back = f"localhost:5001/approved/back-{forge.RUN}"
    signing.cosign("load", "--dir", layout, f"{back}:again")
    key = ("--key", signing.KEYS / "release.pub", "--rekor-threshold=0", f"{back}@sha256:{first.digest}")
    signing.cosign("verify", *key)
    signing.cosign("verify-attestation", "--type", signing.TYPE, *key)
    operation = beta.create("back", f"{back}@sha256:{first.digest}", replicas=1)
    beta.approve(operation)
    beta.reach(operation, "Ready")


def provenance_of_another(picture, other):
    """Attaches the provenance of another image, as somebody could who may only write to the registry."""
    index = json.loads(call("GET", f"/v2/{other.repository}/manifests/sha256-{other.digest}", Accept="application/vnd.oci.image.index.v1+json")[1])
    entry = next(m for m in index["manifests"] if m["annotations"]["dev.sigstore.bundle.predicateType"] == signing.TYPE)
    manifest = json.loads(call("GET", f"/v2/{other.repository}/manifests/{entry['digest']}", Accept=MANIFEST)[1])
    manifest["subject"].update(digest=f"sha256:{picture.digest}", size=int(call("HEAD", f"/v2/{picture.repository}/manifests/sha256:{picture.digest}", Accept=MANIFEST)[0]["Content-Length"]))
    text = json.dumps(manifest).encode()
    digest = "sha256:" + hashlib.sha256(text).hexdigest()
    call("PUT", f"/v2/{picture.repository}/manifests/{digest}", text, Content_Type=MANIFEST)
    tag = f"/v2/{picture.repository}/manifests/sha256-{picture.digest}"
    index = json.loads(call("GET", tag, Accept="application/vnd.oci.image.index.v1+json")[1])
    index["manifests"].append({**entry, "digest": digest, "size": len(text)})
    call("PUT", tag, json.dumps(index).encode(), Content_Type="application/vnd.oci.image.index.v1+json")
    found = json.loads(base64.b64decode(json.loads(call("GET", f"/v2/{picture.repository}/blobs/{manifest['layers'][0]['digest']}")[1])["dsseEnvelope"]["payload"]))
    assert found["subject"][0]["digest"]["sha256"] == other.digest, found


@check("without a signature and a provenance by the right people for this very image, nothing is copied or approved")
def _():
    bad = {"unsigned": image("unsigned", key=None), "foreign": image("foreign", key="other.key"), "unproved": image("unproved", builder=None),
           "elsewhere": image("elsewhere", builder="https://sanad.internal/builders/other"), "swapped": image("swapped", builder=None),
           "forged": image("forged", builder=None)}
    provenance_of_another(bad["swapped"], IMAGES["first"])
    signing.attest(bad["forged"].reference, key="other.key")
    operations = {name: alpha.create(name, picture) for name, picture in bad.items()}
    alpha.approve(*operations.values())
    said_no = {}
    for name, operation in operations.items():
        ended = alpha.reach(operation, "Failed", "policy_blocked")
        assert not copied(bad[name]) and ledger(bad[name]) is None and listed(bad[name]) is None, name
        assert "mergeCommit" not in ended, ended
        said_no[name] = next(e["because"] for e in platform.merge_service.entries() if e.get("image") == bad[name].reference and "because" in e)
    assert "another builder" in said_no["elsewhere"] and all("no signature" in said_no[n] for n in ("unsigned", "foreign")) \
        and all("no provenance" in said_no[n] for n in ("unproved", "swapped", "forged")), said_no
    evidence("refused.json").write_text(json.dumps(said_no, indent=1) + "\n")
    return f"{len(bad)} images"


@check("the service is killed at any moment of a decision: no image is ever approved without a complete copy")
def _():
    # One image after the other, so that every kill hits a decision. If one hits the merge call after it,
    # the next process waits for that call, here for two seconds. In real use it is a minute (M0-06).
    beta.pause()                                        # these apps only have to merge
    platform.merge_service.stop()
    incoming, states = folder() / "incoming", dict.fromkeys(("nothing", "half a copy", "a copy", "the approval in the ledger", "the approval in both lists"), 0)
    pictures = [image(f"killed-{n}") for n in range(8)]
    operations = [beta.create(f"killed-{n}", picture, replicas=1) for n, picture in enumerate(pictures)]
    for n, (picture, operation) in enumerate(zip(pictures, operations)):
        beta.approve(operation)
        moment = 0.1 + 0.01 * n
        while listed(picture) is None:
            left = len(list(incoming.iterdir()))
            platform.merge_service.start(merge_timeout="2s")
            time.sleep(moment)
            platform.merge_service.stop(kill=True)
            moment += 0.1
            approved, there = ledger(picture), copied(picture)
            if there:
                parts(picture)
            assert there or not approved, f"{picture.reference} is approved without a copy"
            assert approved or not listed(picture), f"only the cluster has {picture.reference} as approved"
            states["the approval in both lists" if listed(picture) else "the approval in the ledger" if approved else "a copy" if there
                   else "half a copy" if len(list(incoming.iterdir())) > left else "nothing"] += 1
        platform.merge_service.start(merge_timeout="2s")
        beta.merged(operation)
        platform.merge_service.stop()
        assert listed(picture) == "approved" and len(parts(picture)[1]) == 2
    platform.merge_service.start()
    beta.pause(False)
    return f"{sum(states.values())} kills. They left " + ", ".join(f"{what} {n} times" for what, n in states.items())


@check("while the recovery store takes no copy, only a new image waits, and the reason says so")
def _():
    stuck, known = image("stuck"), IMAGES["first"]
    (folder() / "blobs" / "sha256").chmod(0o500), folder().chmod(0o500)
    try:
        waits, passes = alpha.create("stuck", stuck, replicas=1), alpha.create("known", known, replicas=1)
        alpha.approve(waits, passes)
        found = alpha.reach(waits, "AwaitingApproval", "image_unverified")
        alpha.reach(passes, "Ready")
        assert ledger(stuck) is None and alpha.operation(waits)["state"] == "AwaitingApproval"
    finally:
        folder().chmod(0o700), (folder() / "blobs" / "sha256").chmod(0o700)
    alpha.reach(waits, "Ready")
    assert copied(stuck)
    return f"{found['message']} {found['nextAction']}"


@check("a copy that disappears is made again")
def _():
    lost = IMAGES["first"]
    (folder() / f"{lost.digest}.json").unlink()
    platform.merge_service.stop()
    platform.merge_service.start()                      # it compares when it starts, and every five minutes
    until(lambda: copied(lost), "the copy to come back", 60)


@check("the image of a running app is revoked and one of its Pods is deleted: no replacement, the others serve, and sanad says why")
def _():
    global asked
    first = IMAGES["first"]
    asked = Requests(alpha, "shop")
    started = time.monotonic()
    printed = revoke(platform, first, "A test of package 3.1")
    assert printed[0].startswith(f"sha256:{first.digest} is revoked") and f"{alpha.name}/shop" in printed[1] and f"{beta.name}/back" in printed[1], printed
    assert ledger(first) == {"state": "revoked", "reason": "A test of package 3.1"} and listed(first) == "revoked", ledger(first)
    alpha.health("shop", "Ready", "image_revoked")
    before = {p["metadata"]["name"] for p in alpha.pods("shop")}
    victim = sorted(before)[0]
    deleted = time.monotonic()
    alpha.kubectl("delete", "pod", victim, "--wait=false")
    found = alpha.health("shop", "Degraded", "image_revoked")
    refused = until(lambda: events(alpha, "ReplicaSet", "every image digest must be approved, and not revoked"), "the refusal", 60)
    time.sleep(20)                                      # no replacement comes later either
    assert {p["metadata"]["name"] for p in alpha.pods("shop")} == before - {victim}
    assert alpha.app("shop")["health"]["replicas"] == {"desired": 3, "available": 2}, alpha.app("shop")
    answers = asked.since(started)
    assert set(answers) == {"a"} and answers["a"] > 50, (answers, asked.gaps(deleted))
    # A container that ends inside a Pod is not a new Pod, so it may start again. The Service only
    # notices its end after a moment, and requests to this Pod can fail until then.
    pod = alpha.pods("shop")[0]
    container = pod["status"]["containerStatuses"][0]
    run("docker", "exec", pod["spec"]["nodeName"], "crictl", "stop", container["containerID"].split("//")[1])
    until(lambda: next(p["status"]["containerStatuses"][0] for p in alpha.pods("shop") if p["metadata"]["name"] == pod["metadata"]["name"])["restartCount"] > container["restartCount"], "the restart", 60)
    until(lambda: alpha.app("shop")["health"]["replicas"]["available"] == 2, "both Pods", 60)
    again = time.monotonic()
    time.sleep(5)
    assert set(asked.since(again)) == {"a"}, asked.gaps(again)
    text, status = said(dana, "app", "status", "--name", "shop"), dana.sanad("app", "status", "--name", "shop")
    evidence("status.txt").write_text(text)
    assert status["health"]["status"] == "Degraded" and status["health"]["reason"] == "image_revoked", status
    assert "The image was revoked" in text and "another image" in text and "2 of 3" in text, text
    return f"{answers['a']} requests and none without an answer. The cluster says: {refused[0].split('denied request: ')[-1][:120]}"


@check("the revocation is final, also for the cluster's list: a request that waits for its merge fails, and nobody can make a new one")
def _():
    first, waiting = IMAGES["first"], IMAGES["stuck"]
    assert revoke(platform, first, "Once more")[0].startswith(f"sha256:{first.digest} is revoked") and ledger(first)["reason"] == "A test of package 3.1"
    kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p", json.dumps({"data": {first.digest: "approved"}}))
    platform.merge_service.stop()
    platform.merge_service.start()
    until(lambda: listed(first) == "revoked", "the list to be corrected", 60)
    late = alpha.change("known", waiting, replicas=2)
    alpha.reach(late, "AwaitingApproval")
    revoke(platform, waiting, "It came too late")
    alpha.approve(late)
    alpha.reach(late, "Failed", "image_revoked")
    for picture in (first, waiting):
        status, answer = alpha.developer.request(alpha.path("known", "changes"), {"baseRelease": alpha.app("known")["desiredRelease"], "spec": lab.wanted(picture)})
        assert (status, answer["code"]) == (422, "policy_denied") and "revoked" in json.dumps(answer["violations"]), answer
    return answer["violations"][0]["message"]


@check("a reviewed release with an allowed image makes the app whole again")
def _():
    started = time.monotonic()
    operation = alpha.change("shop", image("next"), replicas=3)
    alpha.approve(operation)
    alpha.reach(operation, "Ready")
    alpha.health("shop", "Ready")
    answers = asked.since(started)
    assert None not in answers, answers
    return f"{answers['a']} requests and none without an answer"


@check("a revocation stops a rollout: the operation is Blocked, and closing it makes room for an allowed image")
def _():
    bad = image("bad")
    operation = alpha.change("shop", bad, replicas=3, FIXTURE_READY_AFTER=15)
    alpha.approve(operation)
    alpha.reach(operation, "Progressing")
    until(lambda: any(bad.digest in p["spec"]["containers"][0]["image"] for p in alpha.pods("shop")), "the first new Pod", 60)
    started = time.monotonic()
    revoke(platform, bad, "It was bad")
    blocked = alpha.reach(operation, "Blocked", "image_revoked")
    dana.sanad("app", "update", "--file", str(spec(image("good"))), ends=6)                    # one operation at a time
    mona.sanad("operation", "close", operation, "--comment", "Its image was revoked")
    ended = until(lambda: (now := alpha.operation(operation))["final"] and now, "the operation to end", 60)
    fix = dana.sanad("app", "update", "--file", str(spec(IMAGES["good"])))["id"]
    alpha.approve(fix)
    alpha.reach(fix, "Ready")
    answers = asked.since(started)
    assert None not in answers, answers
    return f"it ended as {ended['state']}, {ended['reason']}. {blocked['nextAction']}"


def spec(picture):
    file = dana.home / "shop.json"
    file.write_text(json.dumps({"name": "shop", "spec": lab.wanted(picture, replicas=3)}))
    return file


@check("no output holds a password or a token")
def _():
    asked.stop()
    secrets = [forge.key("merge-service.token"), lab.lib.secret("cluster/merge-service"), journals.password("merge_service"), lab.lib.secret("cosign/password")]
    texts = [p for p in evidence("x").parent.iterdir() if p.is_file()]
    for text in texts:
        assert not any(s in text.read_text(errors="ignore") for s in secrets), text.name
    return f"{len(texts)} files"


if __name__ == "__main__":
    main()
