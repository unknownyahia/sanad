#!/usr/bin/env python3
"""M0-07 and M0-08: Argo CD's identities, refusals, retries and refresh.

Creates the two repositories that contracts/tests/test_argocd.py needs, argo-a/apps and
argo-b/apps, and runs `make check-argocd` on them. They have no protection, because the test
overwrites main. Argo CD may read them from every project, so that no wrong identity setting
is stopped by a missing password. Afterwards it keeps the audit events of this run.
"""
import argparse
import contextlib
import datetime
import json
import subprocess
import sys

import forge
from forge import HOST, OPERATOR, api, key, must
from lib import ROOT, evidence, kubectl

TENANTS, WRITER, READER = ("argo-a", "argo-b"), "argo-writer", "guest"


def repositories():
    forge.accounts(WRITER, READER)
    for name in TENANTS:
        must(api(OPERATOR, "POST", "/orgs", {"username": name, "visibility": "public"}), 422)
        must(api(OPERATOR, "POST", f"/orgs/{name}/repos", {"name": "apps", "private": False, "default_branch": "main"}), 409)
        must(api(OPERATOR, "PUT", f"/repos/{name}/apps/collaborators/{WRITER}", {"permission": "write"}))
        rules = must(api(OPERATOR, "GET", f"/repos/{name}/apps/branch_protections")).json
        assert not rules, f"{name}/apps has a protection rule"


@contextlib.contextmanager
def access(address):
    """Argo CD's way into both repositories, because the forge shows nothing to somebody without an account."""
    names = [f"repository-{name}" for name in TENANTS]
    kubectl("apply", "-f", "-", stdin=json.dumps({"apiVersion": "v1", "kind": "List", "items": [
        {"apiVersion": "v1", "kind": "Secret", "metadata": {"name": f"repository-{name}", "namespace": "argocd", "labels": {"argocd.argoproj.io/secret-type": "repository"}},
         "stringData": {"type": "git", "url": address.format(tenant=name), "username": READER, "password": key(f"{READER}.token")}} for name in TENANTS]}))
    try:
        yield
    finally:
        kubectl("delete", "secret", *names, "-n", "argocd", "--ignore-not-found")


def audit(since):
    """The writes to Applications in the two namespaces since the start. The API server never logs their content."""
    log = subprocess.run(["docker", "exec", "sanad-control-plane", "sh", "-c", "cat /var/log/kubernetes/audit/*.log"],
                         capture_output=True, text=True, check=True).stdout
    kept = []
    for line in log.splitlines():
        if '"sanad.internal"' not in line:
            continue
        event = json.loads(line)
        about = event.get("objectRef", {})
        if about.get("apiGroup") == "sanad.internal" and about.get("namespace") in TENANTS and event["requestReceivedTimestamp"] >= since:
            kept.append(line)
    evidence("audit.log").write_text("\n".join(kept) + "\n")
    return len(kept)


if __name__ == "__main__":
    options = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    options.add_argument("--refusal-minutes", type=float, default=10)
    chosen = options.parse_args()
    repositories()
    started = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S")
    read, push = "http://sanad-forge:3000/{tenant}/apps.git", f"http://{WRITER}:{key(WRITER + '.token')}@{HOST}/{{tenant}}/apps.git"
    # Without -s, make would print the address with the token.
    with access(read):
        done = subprocess.run(["make", "-s", "check-argocd", f"READ_URL={read}", f"PUSH_URL={push}", f"ARGS=--refusal-minutes {chosen.refusal_minutes:g}"], cwd=ROOT)
    print(f"{audit(started)} audit events of this run are kept in audit.log")
    sys.exit(done.returncode)
