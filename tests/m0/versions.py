#!/usr/bin/env python3
"""Compares every line of versions.lock with this computer, the lab, and what the Makefile downloads."""
import hashlib
import json
import re
import urllib.request
from concurrent.futures import ThreadPoolExecutor

from lib import ROOT, check, lock, main, objects, run

compared = set()                                    # the lines that a check has compared; the last check wants all of them


def compare(kind, found):
    """found holds pairs: a name and its digest, or a tool and its version. Returns their number."""
    known, column = lock(), 0 if kind == "tool" else 1
    wrong = [f"{name}: {value}" for name, value in found if known.get((kind, name), ("", ""))[column] != value]
    assert found and not wrong, wrong or f"found no {kind}"
    compared.update((kind, name) for name, _ in found)
    return len(found)


def published(image):
    """The digest that a registry gives for a tag."""
    return run("docker", "buildx", "imagetools", "inspect", image, "--format", "{{.Manifest.Digest}}")


def containers():
    """The images of the project's containers: the kind nodes and the services."""
    names = [n for n in run("docker", "ps", "--format", "{{.Names}}").splitlines() if n.startswith("sanad-")]
    images = [c["Config"]["Image"].split("@") for c in json.loads(run("docker", "inspect", *names))]
    return [(image.rsplit(":", 1)[0], digest) for image, digest in images]


def pod_images():
    """The images that the cluster pulled. The others came inside the node image."""
    found = set()
    for pod in objects("pods", "-A"):
        status = pod["status"]
        for c in status.get("containerStatuses", []) + status.get("initContainerStatuses", []):
            name, _, digest = c["imageID"].partition("@")
            if digest and "/import-" not in name:
                found.add((name, digest))
    return found


@check("every tool has the version in versions.lock")
def _():
    tools = {"go": "go version", "kubectl": "kubectl version --client", "kind": "kind version", "cosign": "cosign version"}
    found = [(tool, re.search(r"\d+\.\d+\.\d+", run(*command.split()))[0]) for tool, command in tools.items()]
    compare("tool", found)
    return ", ".join(" ".join(pair) for pair in found)


@check("every running container has the digest in versions.lock")
def _():
    return f"{compare('image', containers())} containers"


@check("every image that the cluster pulled has the digest in versions.lock")
def _():
    lab = {(n, d) for n, d in pod_images() if n.startswith("localhost:5001/")}  # built here; the next check has them
    return f"{compare('image', pod_images() - lab)} images"


@check("the lab's registry holds both test images with the digests in versions.lock")
def _():
    names = [name for kind, name in lock() if kind == "fixture"]
    return f"{compare('fixture', [(name, published(f'localhost:5001/{name}')) for name in names])} images"


@check("busybox, which the checks use as a client, has the digest and the version in versions.lock")
def _():
    version, digest = lock()["image", "busybox"]
    said = run("docker", "run", "--rm", "--network", "none", "--memory", "64m", f"busybox@{digest}", "busybox").splitlines()[0]
    assert f" v{version} " in said, said
    compared.add(("image", "busybox"))
    return said


@check("metrics-server and the tests' browser have the digests in versions.lock at their own registries")
def _():
    names = "registry.k8s.io/metrics-server/metrics-server", "chromedp/headless-shell"
    compare("image", [(name, published(f"{name}:{lock()['image', name][0]}")) for name in names])


@check("axe-core, with which the tests look for barriers, has the checksum in versions.lock")
def _():
    version = lock()["script", "axe-core"][0]
    text = urllib.request.urlopen(f"https://registry.npmjs.org/axe-core/-/axe-core-{version}.tgz", timeout=60).read()
    compare("script", [("axe-core", "sha256:" + hashlib.sha256(text).hexdigest())])


@check("the scanners have the versions and the checksums in versions.lock at their own projects")
def _():
    found = []
    for name in ("syft", "grype"):
        version = lock()["scanner", name][0]
        sums = urllib.request.urlopen(f"https://github.com/anchore/{name}/releases/download/v{version}/{name}_{version}_checksums.txt", timeout=60).read().decode()
        found.append((name, "sha256:" + re.search(rf"^(\w{{64}})  {name}_{version}_linux_amd64\.tar\.gz$", sums, re.M)[1]))
    compare("scanner", found)
    version = lock()["scanner", "govulncheck"][0]
    assert run("go", "list", "-m", f"golang.org/x/vuln@v{version}") == f"golang.org/x/vuln v{version}"
    compared.add(("scanner", "govulncheck"))
    return "syft, grype and govulncheck"


@check("the manifests that `make lab` downloads have the checksum in versions.lock")
def _():
    urls = re.findall(r"= (https://\S+\.yaml)", (ROOT / "Makefile").read_text())

    def digest(url):
        return "sha256:" + hashlib.sha256(urllib.request.urlopen(url, timeout=30).read()).hexdigest()
    with ThreadPoolExecutor() as pool:
        found = [(url.rsplit("/", 1)[1], value) for url, value in zip(urls, pool.map(digest, urls))]
    return f"{compare('manifest', found)} files"


@check("no line of versions.lock was left out")
def _():
    left = set(lock()) - compared
    assert not left, left
    return f"{len(compared)} lines"


if __name__ == "__main__":
    main()
