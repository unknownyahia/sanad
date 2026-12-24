#!/usr/bin/env python3
"""Package 2.3: the API as a process, with lost answers and a database that stands still.

    tests/m2/m2_03_api.py            # needs `make services`, about a minute

The Go tests compare every answer with openapi.yaml. This one adds what only a real process
can show: it is killed after the journal has stored a request, before the client knows.
"""
import threading
import time

import lab
from lab import call
from lib import check, main, run
from test_schema import uuid7

APPS = "/v1/tenants/alpha/applications"


def body(name, port=8080):
    return {"name": name, "spec": {"image": "localhost:5001/approved/fixture@sha256:" + "1" * 64, "port": port, "resources": {
        "requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"cpu": "100m", "memory": "32Mi"}}}}


def count(app):
    return journal.one("operator", "SELECT count(*) FROM platform.operations WHERE app_name = %s", app)


@check("a request is accepted, and its operation can be followed")
def _():
    global journal, api, dana
    lab.build("platform-api")
    journal = lab.journals.database("m2_03")
    tenant = journal.one("operator", "INSERT INTO platform.tenants (name, namespace, repository, first_commit, status) VALUES ('alpha', 'alpha', 'alpha/apps', %s, 'Active') RETURNING id", "f" * 40)
    who = journal.one("operator", "INSERT INTO platform.principals (issuer, subject, name) VALUES (%s, %s, 'dana') RETURNING id", lab.people.ISSUER, lab.subject("dana"))
    journal.sql("operator", "INSERT INTO platform.memberships VALUES (%s, %s, 'developer')", tenant, who)
    api = lab.api(journal)
    dana = lab.Person("dana")
    status, op = dana.request(APPS, body("first"))
    assert status == 202 and op["state"] == "Accepted", (status, op)
    status, found = dana.call("GET", f"/v1/operations/{op['id']}")
    assert status == 200 and found == op, (status, found)
    return f"{op['nextAction']}"


@check("the API dies after the commit and before its answer, 10 times: the same request then gives the same operation")
def _():
    global api
    epoch, retried = dana.call("GET", "/v1/platform")[1]["recoveryEpoch"], []
    for i in range(10):
        app, key, lost = f"lost-{i}", uuid7(), []
        send = threading.Thread(target=lambda: lost.append(attempt(app, key, epoch)))
        send.start()
        while not count(app):
            time.sleep(0.0005)
        api.stop(kill=True)
        send.join()
        stored = journal.one("operator", "SELECT id::text FROM platform.operations WHERE app_name = %s", app)
        api = lab.api(journal)
        status, op = dana.request(APPS, body(app), key, epoch)
        assert (status, op["id"], count(app)) == (200, stored, 1), (status, op, count(app))
        retried.append(lost[0])
    without = sum(1 for r in retried if r is None)
    assert without > 0, "every answer arrived before the process was dead, so the check has shown nothing"
    return f"in {without} of them the first answer never arrived"


def attempt(app, key, epoch):
    try:
        return dana.request(APPS, body(app), key, epoch)[0]
    except Exception:                                       # the connection is cut
        return None


@check("20 clients repeat one request at the same moment, and all of them get one operation")
def _():
    key, epoch, answers = uuid7(), dana.call("GET", "/v1/platform")[1]["recoveryEpoch"], []
    crowd = [threading.Thread(target=lambda: answers.append(dana.request(APPS, body("crowd"), key, epoch))) for _ in range(20)]
    [t.start() for t in crowd]
    [t.join() for t in crowd]
    assert len({op["id"] for _, op in answers}) == 1 and sorted(s for s, _ in answers) == [200] * 19 + [202], [s for s, _ in answers]


@check("while the database stands still, the API says so within its deadline, and works again afterwards")
def _():
    run("docker", "pause", "sanad-database")
    try:
        started = time.monotonic()
        status, problem = dana.request(APPS, body("later"), epoch=journal_epoch)
        took = time.monotonic() - started
        ready, alive = call("GET", "/readyz")[0], call("GET", "/healthz")[0]
    finally:
        run("docker", "unpause", "sanad-database")
    assert status == 503 and problem["code"] == "dependency_unavailable", (status, problem)
    assert took < 15 and (ready, alive) == (503, 200), (took, ready, alive)
    lab.until(lambda: call("GET", "/readyz")[0] == 200, "the API to be ready again", 30)
    status, op = dana.request(APPS, body("later"))
    assert status == 202 and count("later") == 1, (status, op)
    return f"the answer came after {took:.0f} s"


journal_epoch = lab.journals.EPOCH

if __name__ == "__main__":
    main()
