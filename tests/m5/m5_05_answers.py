#!/usr/bin/env python3
"""Package 5.5, sections 3 and 6 of the protocol: how fast the API answers, and what the lab needs meanwhile.

    lab/venv/bin/python -B tests/m5/m5_05_answers.py                                  # through scripts/evidence.py 5.5, half an hour
    lab/venv/bin/python -B tests/m5/m5_05_answers.py --quiet 1 --minutes 1 --rounds 3 # a trial

First nobody asks for anything, and the script writes down what every part of the lab needs. Then the
status of an app is read 20 times a second, at times that are fixed in advance. The first minute does not
count. Then five clients ask at the same moment, each for a change of its own app, and withdraw it.
answers.csv has one line for each request.
"""
import argparse
import json
import sys
import threading
import time

import bench
from bench import OTHERS, SMALL, Schedule, Table, spec
import figures
import resources
from lib import check, evidence, main

options = argparse.ArgumentParser()
options.add_argument("--quiet", type=float, default=10, help="minutes without load")
options.add_argument("--minutes", type=float, default=10, help="minutes with 20 reads a second")
options.add_argument("--rounds", type=int, default=40)
options = options.parse_args()
sys.argv[1:] = []
TRIAL = (options.quiet, options.minutes, options.rounds) != (10, 10, 40)
RATE, WARM, LIMIT, CLIENTS = 20, 60 if not TRIAL else 10, 5, 5
LAB, times = {}, {}


@check("the lab runs the code of this commit, and all apps are Ready")
def _():
    said = bench.candidate()
    LAB["images"] = found = bench.images()
    LAB["alpha"], LAB["beta"] = alpha, beta = bench.teams()
    bench.approved(alpha, found["still"])
    for app in OTHERS:
        beta.has(app, spec(found["still"], 1, SMALL))
    alpha.has("bench", spec(found["a"]))
    for n in range(CLIENTS):
        alpha.has(f"asked-{n}", spec(found["still"], 1, SMALL))
    LAB["table"] = Table("answers.csv", "cohort", "number", "due", "done", "seconds", "status", "correct", "counted", "detail")
    LAB["use"] = Table("resources.csv", "at", "name", "cpu", "memory")
    LAB["watch"] = resources.Watch(LAB["use"], every=5)             # the requests take less than a minute
    return said


@check(f"{options.quiet:g} minutes without load")
def _():
    time.sleep(30)                                                  # the last changes come to rest
    times["without load"] = (time.monotonic(), time.monotonic() + options.quiet * 60)
    time.sleep(options.quiet * 60)


@check(f"the status is read {RATE} times a second for {options.minutes:g} minutes")
def _():
    alpha, table = LAB["alpha"], LAB["table"]
    # One person may ask 20 times a second. Two people share the work, so no request is refused for that reason.
    people, warm, count = [alpha.developer, bench.Person("mona")], RATE * WARM, int(RATE * (WARM + options.minutes * 60))
    release = alpha.app("bench")["desiredRelease"]

    def read(number, due):
        try:
            status, answer = people[number % 2].call("GET", alpha.path("bench"))
            wrong = "" if status == 200 and answer["desiredRelease"] == release and answer["health"]["status"] == "Ready" and bench.age(answer["health"]["observedAt"]) <= 30 else str(answer)[:200]
        except Exception as error:
            status, wrong = 0, repr(error)[:200]
        done = time.monotonic()
        if done - due > LIMIT:
            wrong = wrong or "too late"
        table.add(cohort="status-read", number=number, due=due, done=done, seconds=done - due, status=status, correct=not wrong, counted=number >= warm, detail=wrong)

    schedule = Schedule(1 / RATE, count, read, workers=64)
    schedule.wait()
    times["reads"] = (schedule.first + WARM, time.monotonic())
    return f"{count - warm} reads count"


@check(f"{CLIENTS} clients ask {options.rounds} times at the same moment, and every request is withdrawn")
def _():
    alpha, table, still = LAB["alpha"], LAB["table"], LAB["images"]["still"]
    dana, epoch = alpha.developer, alpha.developer.call("GET", "/v1/platform")[1]["recoveryEpoch"]
    apps, attempts = [f"asked-{n}" for n in range(CLIENTS)], Table("withdrawals.csv", "operation", "attempt", "at", "state", "problem")
    bases, began, [(since,)] = [alpha.app(a)["desiredRelease"] for a in apps], time.monotonic(), bench.journal("SELECT now()")
    gate = threading.Barrier(CLIENTS, timeout=120)                  # if one client dies, the others do not wait forever

    def client(n):
        for number in range(options.rounds):
            gate.wait()
            due = time.monotonic()
            try:
                status, answer = dana.request(alpha.path(apps[n], "changes"), {"baseRelease": bases[n], "spec": spec(still, 1, SMALL, FIXTURE_ROUND=number)}, epoch=epoch)
                wrong = "" if status == 202 and answer["state"] == "Accepted" else str(answer)[:200]
            except Exception as error:
                status, wrong = 0, repr(error)[:200]
            done = time.monotonic()
            if done - due > LIMIT:
                wrong = wrong or "too late"
            table.add(cohort="acceptance", number=number * CLIENTS + n, due=due, done=done, seconds=done - due, status=status, correct=not wrong, counted=True, detail=wrong)
            gate.wait()                                             # nobody withdraws while another request is measured
            alpha.take_back(apps[n], lambda **row: attempts.add(at=time.monotonic() - began, **row))
            time.sleep(max(0, due + 1 - time.monotonic()))          # ten requests a second at most, which is what one person may do

    clients = [threading.Thread(target=client, args=(n,)) for n in range(CLIENTS)]
    for one in clients:
        one.start()
    for one in clients:
        one.join()
    times["requests"] = (began, time.monotonic())
    ends, again = alpha.endings(since, *apps), sum(bool(r["problem"]) for r in figures.rows(evidence("withdrawals.csv")))
    assert ends == {"Cancelled": CLIENTS * options.rounds}, ends
    assert [alpha.app(a)["desiredRelease"] for a in apps] == bases, "a withdrawn request has changed an app"
    return f"{ends['Cancelled']} requests withdrawn, with {again} attempts that failed"


@check("the times stay within the limits of the protocol")
def _():
    found = figures.report(evidence("answers.csv").parent, TRIAL)["answers"]
    print(figures.table(found))
    evidence("figures.json").write_text(json.dumps(found, indent=1) + "\n")
    broken = [s for s in found if not s["kept"] or s["rate_limited"]]
    assert not broken and {s["cohort"] for s in found} == {"status-read", "acceptance"}, broken
    return ", ".join(f"{s['cohort']}: p95 {s['p95'] * 1000:.0f} ms" for s in found)


@check("memory and processor stayed within the budget, with and without load")
def _():
    LAB["watch"].stop()
    lines = figures.rows(evidence("resources.csv"))
    use = {name: resources.summary(lines, *span) for name, span in times.items()}
    evidence("use.json").write_text(json.dumps(use, indent=1) + "\n")
    broken = []
    for name, found in use.items():
        ours, graphs, free = found["platform's six processes"], found["Prometheus and Grafana"], found["whole computer"]["least_free_mb"]
        broken += [f"{name}: {words}" for words, bad in (
            (f"only {free} MB free", free < 2048), (f"the six processes need {ours['memory_mb_highest']} MB", ours["memory_mb_highest"] > 512),
            (f"the six processes need {ours['cores']} cores", name == "without load" and ours["cores"] > 0.2),
            (f"Prometheus and Grafana need {graphs['memory_mb_highest']} MB", graphs["memory_mb_highest"] > 1024)) if bad]
    assert not broken, broken
    rest, busy = use["without load"], use["reads"]
    return (f"six processes: {rest[PART]['memory_mb_highest']} MB and {rest[PART]['cores']} cores without load, {busy[PART]['memory_mb_highest']} MB and {busy[PART]['cores']} cores with it. "
            f"At least {min(u['whole computer']['least_free_mb'] for u in use.values())} MB free")


PART = "platform's six processes"

if __name__ == "__main__":
    main()
