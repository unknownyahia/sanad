#!/usr/bin/env python3
"""Package 2.8: the command line, with real sign-ins, the whole platform and the lab cluster.

    tests/m2/m2_08_cli.py            # needs `make lab`, `make services` and `make controller`, about five minutes

release_job.py is what a build service would run: it reads only the JSON of sanad's answers.
The browser, the reviewer and every look behind the platform's back are here.
"""
import json
import os
import pathlib
import re
import signal
import subprocess
import sys
import time
import urllib.parse
import urllib.request

import lab
import lib
from images import Image
from lib import check, evidence, until

JOB = pathlib.Path(__file__).with_name("release_job.py")


def refresh(token):
    """Asks Keycloak for a new access token, as sanad does. Returns the HTTP status."""
    form = urllib.parse.urlencode({"grant_type": "refresh_token", "client_id": "sanad-cli", "refresh_token": token}).encode()
    try:
        with urllib.request.urlopen(f"{lab.people.ISSUER}/protocol/openid-connect/token", form, timeout=30) as answer:
            return answer.status
    except urllib.error.HTTPError as answer:
        return answer.code


@check("people sign in with the browser, the session renews itself, and it ends for good")
def _():
    global platform, alpha, beta, dana, mona, rita, images
    lab.build("sanad")
    platform = lab.Platform("m2_08")
    images = {name: Image(name, like=name) for name in ("a", "b")}
    alpha, beta = platform.tenant("cli-alpha"), platform.tenant("cli-beta", developers=("omar",))
    platform.start()
    dana, mona, rita = (lab.Terminal(name, platform.data, alpha.name) for name in ("dana", "mona", "rita"))
    found = [who.login() for who in (dana, mona)]
    assert found[0]["tenants"] == [{"name": alpha.name, "roles": ["developer"]}], found
    assert found[1]["tenants"] == [{"name": t.name, "roles": ["maintainer"]} for t in (alpha, beta)], found
    assert dana.session.stat().st_mode & 0o777 == 0o600 and dana.session.parent.stat().st_mode & 0o777 == 0o700

    session = json.loads(dana.session.read_text())
    dana.session.write_text(json.dumps({**session, "expiresAt": "2026-01-01T00:00:00Z", "accessToken": "old"}))
    dana.sanad("tenant", "list")
    renewed = json.loads(dana.session.read_text())
    assert renewed["accessToken"] not in (session["accessToken"], "old") and dana.session.stat().st_mode & 0o777 == 0o600

    rita.sanad("auth", "status", ends=3)
    rita.login()
    token = json.loads(rita.session.read_text())["refreshToken"]
    assert refresh(token) == 200
    rita.sanad("auth", "logout")
    assert not rita.session.exists() and refresh(token) == 400
    assert rita.sanad("tenant", "list", ends=3)["code"] == "unauthenticated"
    rita.login()


@check("a script that reads only the JSON output brings a release to Ready, changes it, and removes the app: it needs no other tool")
def _():
    job = subprocess.Popen([sys.executable, "-I", "-B", str(JOB), "web", images["a"].reference, images["b"].reference],
                           stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=dana.env)
    said, serving = [], {}
    for line in job.stdout:
        with open(evidence("release_job.jsonl"), "a") as log:
            log.write(line)
        note = json.loads(line)
        said.append(note)
        if note["what"] == "please review":
            # The reviewer has nothing but this link, and opens it in the forge.
            repo, number = urllib.parse.urlparse(note["link"]).path.strip("/").split("/pulls/")
            assert repo == alpha.forge.repo, note
            until(lambda: alpha.forge.proposal(int(number))["mergeable"], "the forge to call it mergeable", 60, 0.1)
            lab.forge.must(alpha.forge.review("mona", int(number)))
        elif note["what"] == "please close":
            mona.sanad("operation", "close", note["operation"], "--comment", "it does not become ready")
        elif note["what"] == "please remove":
            rita.sanad("app", "decommission", "--name", note["app"], "--confirm", note["app"])
        elif note["what"] == "ended" and note["state"] == "Ready":
            serving[note["operation"]] = {(p["metadata"]["annotations"]["sanad.internal/release-id"], p["spec"]["containers"][0]["image"]) for p in alpha.pods("web")}
    assert job.wait(30) == 0 and said[-1]["what"] == "done", (said[-1:], job.stderr.read()[-1500:])
    ended = [n["state"] for n in said if n["what"] == "ended"]
    assert ended == ["Ready", "Ready", "Degraded", "Ready", "Deleted"], ended
    # What the script was told is what the cluster has seen.
    images_of = dict(zip(serving, ("a", "b", "a")))
    assert serving == {op: {(f"rel-{op}", images[images_of[op]].reference)} for op in serving} and len(serving) == 3, serving
    assert alpha.pods("web") == []
    return f"{len(said)} notes for people, and the states {', '.join(ended)}"


@check("a maintainer reads the whole audit trail in pages, and every operation is complete in it")
def _():
    events, page = [], ()
    while page is not None:
        answer = mona.sanad("audit", "list", "--limit", "7", *page)
        events += answer["items"]
        page = ("--cursor", answer["nextCursor"]) if answer.get("nextCursor") else None
    stored = platform.operator("""SELECT e.operation_id::text, e.sequence, e.to_state FROM platform.operation_events e JOIN platform.operations o ON o.id = e.operation_id
        WHERE o.tenant_id = %s""", alpha.id)
    shown = [(e["operationId"], e["sequence"], e["toState"]) for e in events]
    assert sorted(shown) == sorted(stored) and len(shown) > 30, (len(shown), len(stored), set(shown) ^ set(stored))
    dana.sanad("audit", "list", ends=3)
    return f"{len(events)} events"


@check("every exit code of docs/cli.md that people can cause")
def _():
    file = dana.home / "app.yaml"
    file.write_text(json.dumps({"spec": lab.wanted(images["a"].reference)}))
    create = ("app", "create", "--file", str(file), "--name")
    assert dana.sanad("app", "create", ends=2)["code"] == "usage"
    assert dana.sanad(*create, "codes", "--tenant", beta.name, ends=4)["code"] == "not_found"
    assert mona.sanad(*create, "codes", ends=3)["code"] == "forbidden"
    assert dana.sanad("app", "status", "--name", "nobody", ends=4)["code"] == "not_found"
    other = dana.home / "other.yaml"
    other.write_text(json.dumps({"name": "codes", "spec": lab.wanted("docker.io/library/nginx@sha256:" + "1" * 64)}))
    refused = dana.sanad("app", "create", "--file", str(other), ends=5)
    assert refused["violations"][0]["field"] == "spec.image", refused
    open_one = dana.sanad(*create, "codes")
    refused = dana.sanad(*create, "codes", ends=6)
    assert (refused["code"], refused["operationId"]) == ("app_operation_in_progress", open_one["id"]), refused
    assert not dana.sanad("operation", "get", open_one["id"], "--watch", "--timeout", "1s", ends=9)["final"]
    watch = dana.start("operation", "get", open_one["id"], "--watch", "--output", "json")
    assert json.loads(watch.stdout.readline())["id"] == open_one["id"]
    watch.send_signal(signal.SIGINT)
    assert watch.wait(10) == 130
    platform.operator("UPDATE platform.platform_state SET write_mode = 'restricted', mode_reason = 'to see the exit code'")
    assert dana.sanad(*create, "paused", ends=7)["code"] == "restricted_mode"
    assert dana.sanad("platform", "status")["writeMode"] == "restricted"
    platform.operator("UPDATE platform.platform_state SET write_mode = 'open', mode_reason = NULL")
    dana.sanad("operation", "close", open_one["id"], "--comment", "only a test")
    assert dana.sanad("operation", "get", open_one["id"], "--watch", ends=8)["state"] == "Cancelled"


@check("answers get lost: sanad asks again with the same key, and tells the key if that does not help either")
def _():
    server = lab.loses_answers()
    file = dana.home / "app.yaml"
    # A job without a person brings its own token.
    job = {"SANAD_API": f"http://127.0.0.1:{server.server_port}", "SANAD_TOKEN": lab.Person("dana").token()}
    try:
        lab.Loses.left = 2
        found = dana.sanad("app", "create", "--name", "lost", "--file", str(file), **job)
        assert [status for _, status in lab.Loses.keys] == [202, 200, 200] and len({key for key, _ in lab.Loses.keys}) == 1, lab.Loses.keys
        lab.Loses.left, lab.Loses.keys = 10**6, []
        started = time.monotonic()
        lost = dana.sanad("app", "create", "--name", "lost-for-longer", "--file", str(file), ends=7, **job)
        took, lab.Loses.left = time.monotonic() - started, 0
        assert lost["code"] == "no_answer" and {key for key, _ in lab.Loses.keys} == {lost["idempotencyKey"]}, (lost, lab.Loses.keys)
        again = dana.sanad("app", "create", "--name", "lost-for-longer", "--file", str(file), "--idempotency-key", lost["idempotencyKey"],
                           "--recovery-epoch", lost["recoveryEpoch"], **job)
        stored = platform.operator("SELECT app_name, id::text FROM platform.operations WHERE app_name LIKE 'lost%%'")
        assert sorted(stored) == [("lost", found["id"]), ("lost-for-longer", again["id"])], stored
    finally:
        server.shutdown()
    return f"it gave up after {took:.0f} s"


@check("no command shows a token")
def _():
    text = "".join(evidence(name).read_text() for name in ("commands.txt", "release_job.jsonl"))
    for who in (dana, mona):
        session = json.loads(who.session.read_text())
        for token in (session["accessToken"], session["refreshToken"]):
            assert token not in text and token.split(".")[2] not in text
    assert not re.search(r"eyJ[\w-]+\.[\w-]+\.", text), "something looks like a token"


if __name__ == "__main__":
    lib.main()
