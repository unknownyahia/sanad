#!/usr/bin/env python3
"""Package 5.5, section 7 of the protocol: 100 requests that are sent twice.

    lab/venv/bin/python -B tests/m5/m5_05_twice.py               # through scripts/evidence.py 5.5, about three minutes
    lab/venv/bin/python -B tests/m5/m5_05_twice.py --requests 5  # a trial

Somebody presses the button twice, or a program hears no answer and tries again. Here both requests come at the
same moment, on two connections and with the same key. When the request is withdrawn, it is sent a third time.
All three have to lead to one operation, and no app may change. twice.csv has one line for each request.
"""
import argparse
import json
import sys
import threading
import time

import bench
from bench import SMALL, Table, spec
import figures
from lib import check, evidence, main
from test_schema import uuid7

options = argparse.ArgumentParser()
options.add_argument("--requests", type=int, default=100)
options = options.parse_args()
sys.argv[1:] = []
TRIAL, APPS = options.requests != 100, [f"twice-{n}" for n in range(5)]
LAB = {}


@check("the lab runs the code of this commit, and all apps are Ready")
def _():
    said = bench.candidate()
    LAB["still"], (LAB["alpha"], _) = bench.images()["still"], bench.teams()
    bench.approved(LAB["alpha"], LAB["still"])
    for app in APPS:
        LAB["alpha"].has(app, spec(LAB["still"], 1, SMALL))
    return said


@check(f"{options.requests} requests are sent twice at the same moment and once more after their end, and each is one operation")
def _():
    alpha, table = LAB["alpha"], Table("twice.csv", "cohort", "number", "seconds", "status", "correct", "counted", "operations", "detail")
    dana, epoch, [(since,)] = alpha.developer, alpha.developer.call("GET", "/v1/platform")[1]["recoveryEpoch"], bench.journal("SELECT now()")
    bases = {app: alpha.app(app)["desiredRelease"] for app in APPS}

    for number in range(options.requests):
        app, key, answers = APPS[number % len(APPS)], uuid7(), {}
        wanted, gate = {"baseRelease": bases[app], "spec": spec(LAB["still"], 1, SMALL, FIXTURE_ROUND=number)}, threading.Barrier(2, timeout=30)

        def send(who):
            try:
                gate.wait()
                answers[who] = dana.request(alpha.path(app, "changes"), wanted, key, epoch)
            except Exception as error:
                answers[who] = 0, {"problem": repr(error)[:200]}

        began, both = time.monotonic(), [threading.Thread(target=send, args=(who,)) for who in ("one", "two")]
        for one in both:
            one.start()
        for one in both:
            one.join()
        seconds = time.monotonic() - began
        alpha.take_back(app, lambda **row: None)
        send_again = dana.request(alpha.path(app, "changes"), wanted, key, epoch)
        [(stored,)] = bench.journal("SELECT count(*) FROM platform.operations WHERE idempotency_key = %s", key)
        status, ids = sorted(s for s, _ in answers.values()), {a.get("id") for _, a in (*answers.values(), send_again)}
        # The first one gets 202, everybody who repeats it gets 200, and all of them hear of the same operation.
        right = status == [200, 202] and send_again[0] == 200 and send_again[1]["state"] == "Cancelled" and len(ids) == 1 and stored == 1
        table.add(cohort="twice", number=number, seconds=seconds, status=" ".join(map(str, (*status, send_again[0]))), correct=right, counted=True, operations=stored, detail="" if right else str((answers, send_again))[:300])
        time.sleep(max(0, began + 0.4 - time.monotonic()))         # one person may ask 20 times a second

    ends = alpha.endings(since, *APPS)
    assert ends == {"Cancelled": options.requests}, ends
    now = {app: alpha.app(app) for app in APPS}
    assert {app: a["desiredRelease"] for app, a in now.items()} == bases and {a["health"]["status"] for a in now.values()} == {"Ready"}, "a repeated request has changed an app"
    found = figures.report(evidence("twice.csv").parent, TRIAL)["twice"]
    evidence("figures.json").write_text(json.dumps(found, indent=1) + "\n")
    assert all(s["kept"] and s["correct"] == options.requests for s in found), found
    return f"{found[0]['correct']} of {found[0]['attempts']}, and no app has changed"


if __name__ == "__main__":
    main()
