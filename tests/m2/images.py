"""New signed images in the lab's registry. Nobody has decided about one yet, so each of them
takes the merge service through its whole decision.
"""
import hashlib
import http.client
import json
import re

import lab                                      # first: it makes the helpers of M0 importable
from lab import forge
from lib import run
from signing import BUILDER, attest, sign

REGISTRY = "127.0.0.1:5001"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"


def call(method, path, body=None, **head):
    line = http.client.HTTPConnection(REGISTRY, timeout=30)
    try:
        line.request(method, path, body, {k.replace("_", "-"): v for k, v in head.items()})
        answer = line.getresponse()
        text = answer.read()
        assert answer.status < 300, f"{method} {path}: {answer.status} {text[:200]}"
        return answer.headers, text
    finally:
        line.close()


def upload(repository, content):
    digest = "sha256:" + hashlib.sha256(content).hexdigest()
    head, _ = call("POST", f"/v2/{repository}/blobs/uploads/")
    place = re.sub(r"^https?://[^/]+", "", head["Location"])
    call("PUT", f"{place}{'&' if '?' in place else '?'}digest={digest}", content, Content_Type="application/octet-stream")
    return {"digest": digest, "size": len(content)}


class Image:
    """An image that differs from all others by a label. like is the tag of the test service whose
    content it gets. Without it, the image is empty. The rules do not care, but it cannot run.
    Without a key it is not signed, and without a builder it has no provenance."""

    def __init__(self, name, like=None, key="release.key", builder=BUILDER):
        self.repository, self.tag = "approved/fixture" if like else "approved/demo", f"{forge.RUN}-{name}"
        if like:
            _, text = call("GET", f"/v2/{self.repository}/manifests/{like}", Accept=f"{MANIFEST}, application/vnd.docker.distribution.manifest.v2+json")
            manifest = json.loads(text)
            _, text = call("GET", f"/v2/{self.repository}/blobs/{manifest['config']['digest']}")
            config = json.loads(text)
        else:
            manifest = {"schemaVersion": 2, "mediaType": MANIFEST, "config": {"mediaType": "application/vnd.oci.image.config.v1+json"}, "layers": []}
            config = {"architecture": "amd64", "os": "linux", "config": {}, "rootfs": {"type": "layers", "diff_ids": []}}
        config["config"]["Labels"] = {"run": self.tag}
        self.config = json.dumps(config).encode()
        manifest["config"].update(upload(self.repository, self.config))
        self.manifest, self.media = json.dumps(manifest).encode(), manifest["mediaType"]
        call("PUT", f"/v2/{self.repository}/manifests/{self.tag}", self.manifest, Content_Type=self.media)
        self.digest = hashlib.sha256(self.manifest).hexdigest()
        self.reference = f"localhost:5001/{self.repository}@sha256:{self.digest}"
        if key:
            sign(self.reference, key)
        if key and builder:
            attest(self.reference, key, builder)

    def lose(self, whole=False, signed=False):
        """The registry loses a part of the image. A worker that does not have it yet cannot pull it any more.
        With whole, the registry does not know the image at all any more. With signed, its signature and its
        provenance are gone as well, as in a registry that is new and empty."""
        lost = [self.digest if whole else hashlib.sha256(self.config).hexdigest()]
        place = "/var/lib/registry/docker/registry/v2"
        if signed:
            _, text = call("GET", f"/v2/{self.repository}/manifests/sha256-{self.digest}", Accept="application/vnd.oci.image.index.v1+json")
            bundles = [m["digest"].removeprefix("sha256:") for m in json.loads(text)["manifests"]]
            assert len(bundles) == 2, f"{len(bundles)} instead of a signature and a provenance"
            lost += bundles
            run("docker", "exec", "sanad-registry", "rm", "-r", f"{place}/repositories/{self.repository}/_manifests/tags/sha256-{self.digest}")
        run("docker", "exec", "sanad-registry", "rm", "-r", *(f"{place}/blobs/sha256/{digest[:2]}/{digest}" for digest in lost))

    def find(self):
        """The registry has everything again."""
        upload(self.repository, self.config)
        call("PUT", f"/v2/{self.repository}/manifests/{self.tag}", self.manifest, Content_Type=self.media)
