#!/usr/bin/env python3
"""Plays the service that builds images in a company, because the lab has none.

    scripts/signing.py localhost:5001/approved/fixture:a …      # `make images` runs this after `make fixture`

It puts the images into the lab's registry, signs them, says how they were built, and shows the
addresses that an app can name. The platform trusts no image without both. `make services` has
made the key in lab/secrets/cosign.
"""
import hashlib
import json
import os
import pathlib
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
KEYS = ROOT / "lab" / "secrets" / "cosign"
PLAN = ROOT / "lab" / "signing-config.json"
BUILDER = "https://sanad.internal/builders/lab"
TYPE = "https://slsa.dev/provenance/v1"


def run(*words, ok=True, **env):
    out = subprocess.run([str(w) for w in words], capture_output=True, text=True, cwd=ROOT, env={**os.environ, **env}, timeout=300)
    if ok and out.returncode:
        raise RuntimeError(f"{' '.join(str(w) for w in words)[:120]}: {(out.stderr or out.stdout).strip()[-600:]}")
    return out.stdout.strip() if ok else out


def cosign(*words, ok=True):
    return run("cosign", *words, ok=ok, COSIGN_PASSWORD=(KEYS / "password").read_text().strip())


def plan():
    """Signs without a public log, because the lab's images are not public either."""
    if not PLAN.exists():
        cosign("signing-config", "create", "--out", PLAN)
    return PLAN


def provenance(builder=BUILDER):
    """The least that SLSA asks for: how the image was built, and by whom."""
    file = ROOT / "lab" / f"provenance-{hashlib.sha256(builder.encode()).hexdigest()[:8]}.json"
    file.write_text(json.dumps({"buildDefinition": {"buildType": "https://sanad.internal/builds/lab/v1", "externalParameters": {"source": "cmd/fixture-service"}},
                                "runDetails": {"builder": {"id": builder}}}))
    return file


def sign(reference, key="release.key"):
    return cosign("sign", "--yes", "--key", KEYS / key, "--signing-config", plan(), reference)


def attest(reference, key="release.key", builder=BUILDER):
    return cosign("attest", "--yes", "--key", KEYS / key, "--signing-config", plan(), "--type", TYPE, "--predicate", provenance(builder), reference)


def publish(tag):
    """Returns the address of the image with its digest. An image that has its signature and its provenance gets no second ones."""
    run("docker", "push", "-q", tag)
    reference = f"{tag.rsplit(':', 1)[0]}@{run('docker', 'buildx', 'imagetools', 'inspect', tag, '--format', '{{.Manifest.Digest}}')}"
    trust = ("--key", KEYS / "release.pub", "--rekor-threshold=0", reference)
    if cosign("verify", *trust, ok=False).returncode:
        sign(reference)
    if cosign("verify-attestation", "--type", TYPE, *trust, ok=False).returncode:
        attest(reference)
    return reference


if __name__ == "__main__":
    if not sys.argv[1:] or sys.argv[1].startswith("-"):
        sys.exit(__doc__)
    try:
        for name in sys.argv[1:]:
            print(f"{name.rsplit('/', 1)[1]}  {publish(name)}", flush=True)
    except (OSError, RuntimeError) as error:
        sys.exit(str(error))
