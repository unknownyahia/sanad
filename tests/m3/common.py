"""What the M3 checks share, on top of the helpers of M1 and M2."""
import importlib.util
import json
import pathlib
import subprocess
import sys

TESTS = pathlib.Path(__file__).resolve().parents[1]
sys.path[1:1] = [str(TESTS / "m2")]

import lab                                      # noqa: E402  first: it makes the helpers of M0 importable
from lib import run                             # noqa: E402

found = importlib.util.spec_from_file_location("m1_lab", TESTS / "m1" / "lab.py")
m1 = importlib.util.module_from_spec(found)
found.loader.exec_module(m1)


class Requests(m1.Requests):
    """Asks an app of a tenant five times a second. The answers hold the version of the app and its variables."""

    def __init__(self, tenant, app):
        client = m1.pushed(client_image())
        m1.decide("approved", client)           # it is no app, so no request ever names it
        self.space, self.name = tenant.name, app
        super().__init__(self, client)
        lab.until(lambda: sum(count for version, count in self.since().items() if version) > 5, "the first answers", 60)


def client_image():
    version, digest = m1.lock()["image", "busybox"]
    run("docker", "pull", "-q", f"busybox:{version}@{digest}")
    run("docker", "tag", f"busybox@{digest}", f"localhost:5001/approved/client:{version}")
    return f"localhost:5001/approved/client:{version}"


def revoke(platform, image, reason):
    """What the operator runs. Returns what it prints."""
    service = platform.merge_service
    return run(*service.command(revoke=image.reference, reason=reason, data=platform.data / "revoke")).splitlines()


def said(terminal, *words):
    """What a person reads after a command, without the option for JSON."""
    command = terminal.start(*words)
    out, err = command.communicate(timeout=60)
    assert command.returncode == 0, err
    return out


def events(tenant, kind, word):
    """Messages of the cluster about this kind of object that hold a word."""
    items = json.loads(tenant.kubectl("get", "events", "-o", "json"))["items"]
    return [e["message"] for e in items if e["involvedObject"]["kind"] == kind and word in e["message"]]


__all__ = ["Requests", "events", "lab", "m1", "revoke", "said", "subprocess"]
