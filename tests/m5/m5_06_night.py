#!/usr/bin/env python3
"""Package 5.6: eight hours of one night without a fault.

    lab/venv/bin/python -B tests/m5/m5_06_night.py                          # through scripts/evidence.py 5.6
    lab/venv/bin/python -B tests/m5/m5_06_night.py --hours 0.2 --every 4    # a trial of twelve minutes, with an update every four

Needs `make platform` and `make monitoring`. Every second, somebody reads the status of an app through
the API, and another app of the tenant asks the app itself. Every minute, somebody asks for a change and
withdraws it. Once an hour, a change is approved and rolled out. All times are fixed at the beginning,
and what is missing counts as bad. night.csv has one line for each question, and withdrawals.csv one for
each attempt to withdraw a request.
"""
import argparse
import json
import sys
import threading
import time

import bench
from bench import OTHERS, SMALL, Probe, Schedule, Table, lab, spec
import figures
import resources
from lib import ROOT, check, evidence, main, objects

options = argparse.ArgumentParser()
options.add_argument("--hours", type=float, default=8)
options.add_argument("--every", type=float, default=60, help="minutes between two updates")
options = options.parse_args()
sys.argv[1:] = []
SECONDS, TRIAL = round(options.hours * 3600), options.hours < 8
STORE = (ROOT / "lab" / "platform" / "store").read_text().strip()
LAB = {}


def others():
    """What nobody touches: the Pods of the other tenant, and how often each has started."""
    return {p["metadata"]["uid"]: (p["metadata"]["name"], sum(c["restartCount"] for c in p["status"]["containerStatuses"])) for p in objects("pods", "-n", "team-beta")}


@check("the lab runs the code of this commit, and all apps are Ready")
def _():
    said = bench.candidate()
    LAB["images"] = found = bench.images()
    LAB["alpha"], LAB["beta"] = alpha, beta = bench.teams()
    bench.approved(alpha, found["probe"], found["still"])
    for app in OTHERS:
        beta.has(app, spec(found["still"], 1, SMALL))
    alpha.has("bench", spec(found["a"]))
    alpha.has("asked", spec(found["still"], 1, SMALL))
    LAB["others"] = others()
    return said


@check(f"{options.hours:g} hours pass. Every second two questions, every minute a request, and an update every {options.every:g} minutes")
def _():
    alpha, found = LAB["alpha"], LAB["images"]
    dana, mona = alpha.developer, bench.Person("mona")
    table = Table("night.csv", "cohort", "number", "due", "done", "seconds", "status", "correct", "detail")
    LAB["use"], LAB["updates"] = Table("resources.csv", "at", "name", "cpu", "memory"), []
    releases, base = [alpha.app("bench")["desiredRelease"]], alpha.app("asked")["desiredRelease"]
    disks, epoch = {"before": resources.disk(STORE)}, dana.call("GET", "/v1/platform")[1]["recoveryEpoch"]
    evidence("scheduled.json").write_text(json.dumps({"night-status": SECONDS, "night-service": SECONDS, "night-acceptance": SECONDS // 60}) + "\n")

    def note(cohort, number, due, limit, ask):
        """Asks, and keeps what came back. ask returns (status, what is wrong with the answer)."""
        try:
            status, wrong = ask(number)
        except Exception as error:
            status, wrong = 0, repr(error)[:200]
        done = time.monotonic()
        if not wrong and done - due > limit:
            wrong = "too late"
        table.add(cohort=cohort, number=number, due=due, done=done, seconds=done - due, status=status, correct=not wrong, detail=wrong)

    def read(number):
        status, answer = mona.call("GET", alpha.path("bench"))
        if status != 200:
            return status, str(answer)[:200]
        health = answer["health"]
        wrong = [f"release {answer.get('desiredRelease')}"] if answer.get("desiredRelease") not in releases else []
        wrong += [health["status"]] if health["status"] not in ("Ready", "Progressing") else []
        wrong += [f"seen {bench.age(health['observedAt']):.0f} s ago"] if "observedAt" not in health or bench.age(health["observedAt"]) > 30 else []
        return status, ", ".join(wrong)

    attempts, [(LAB["since"],)] = Table("withdrawals.csv", "operation", "attempt", "at", "state", "problem"), bench.journal("SELECT now()")

    def ask(number):
        try:
            status, answer = dana.request(alpha.path("asked", "changes"), {"baseRelease": base, "spec": spec(found["still"], 1, SMALL, FIXTURE_NIGHT=number)}, epoch=epoch)
        finally:                                                    # also if the answer was lost, because the request can be there all the same
            threading.Thread(target=alpha.take_back, args=("asked", withdrawal), daemon=True).start()
        return status, "" if status == 202 else str(answer)[:200]

    def withdrawal(**row):
        attempts.add(at=time.monotonic() - schedule.first, **row)

    def update(number):
        """One approved change, from the request to Ready."""
        version = "ba"[number % 2]
        began, row = time.monotonic(), {"number": number, "version": version}
        LAB["updates"].append(row)
        operation = alpha.request("bench", spec(found[version], FIXTURE_NIGHT=number))
        releases.append(f"rel-{operation}")
        alpha.approve(operation)
        approved = time.monotonic()
        alpha.reach(operation, "Ready", timeout=900)
        row |= {"operation": operation, "began": round(began - schedule.first), "seconds": round(time.monotonic() - approved, 1)}

    LAB["watch"] = resources.Watch(LAB["use"])
    probe = LAB["probe"] = Probe(alpha.name, found["probe"], service="1,5s,http://bench/")
    clock = time.time() - time.monotonic()
    schedule = Schedule(1, SECONDS, lambda n, due: note("night-status", n, due, 1, read))
    Schedule(60, SECONDS // 60, lambda n, due: note("night-acceptance", n, due, 5, ask), first=schedule.first + 30.5)

    def changes(number, due):
        try:
            update(number)
        except Exception as error:
            LAB["updates"][-1]["failed"] = repr(error)[:400]
    count = max(1, int(SECONDS / 60 / options.every))
    Schedule(options.every * 60, count, changes, workers=4, first=schedule.first + min(600, options.every * 15))
    hour = 0
    while schedule.thread.is_alive():
        schedule.thread.join(timeout=60)
        gone = time.monotonic() - schedule.first
        if gone > (hour + 1) * 3600:
            hour += 1
            disks[f"hour {hour}"] = resources.disk(STORE)
            evidence("disk.json").write_text(json.dumps(disks, indent=1) + "\n")
        evidence("clock.txt").write_text(f"The time of day and the monotonic clock have moved apart by {time.time() - time.monotonic() - clock:.3f} s in {gone:.0f} s\n")
    schedule.wait()
    time.sleep(6)
    probe.stop()
    LAB["watch"].stop()
    disks["after"] = resources.disk(STORE)
    evidence("disk.json").write_text(json.dumps(disks, indent=1) + "\n")
    evidence("updates.json").write_text(json.dumps(LAB["updates"], indent=1) + "\n")
    for a in probe.answers(since=schedule.first, before=schedule.first + SECONDS):
        wrong = a.problem or ("" if a.status == 200 and a.version in ("a", "b") else f"{a.status} {a.version}") or ("too late" if a.done - a.due > 1 else "")
        table.add(cohort="night-service", number=a.number, due=a.due, done=a.done, seconds=a.done - a.due, status=a.status, correct=not wrong, detail=wrong)
    LAB["clock"], LAB["disks"] = time.time() - time.monotonic() - clock, disks
    # Only what this process has measured about itself: whether it was late with its own questions.
    late = [float(r["seconds"]) for r in figures.rows(evidence("night.csv")) if r["detail"] == "too late"]
    return f"{len(probe.answers())} answers of the app, and {len(late)} answers too late"


@check("the computer has neither slept nor started again")
def _():
    # Windows can correct its clock during the night, and M0-01 found it 2.45 s off. A computer that sleeps is away for longer.
    assert abs(LAB["clock"]) < 10, f"the clocks have moved apart by {LAB['clock']:.1f} s"
    return f"{LAB['clock']:.3f} s between the time of day and the monotonic clock"


for name, words in (("night-status", "the status of the app was right within a second"), ("night-service", "the app answered within a second"), ("night-acceptance", "a request was accepted within five seconds")):
    @check(f"{words}, at least 999 times out of 1,000")
    def _(name=name):
        found = next(figures.judged(s, TRIAL) for s in figures.night(figures.rows(evidence("night.csv")), json.loads(evidence("scheduled.json").read_text())) if s["cohort"] == name)
        assert found["kept"], (found, [r for r in figures.rows(evidence("night.csv")) if r["cohort"] == name and r["correct"] == "no"][:10])
        return f"{found['correct']} of {found['attempts']}, median {found['median'] * 1000:.0f} ms, p95 {found['p95'] * 1000:.0f} ms"


@check("every update got from its approval to Ready, and every request for nothing ended as withdrawn")
def _():
    bad = [u for u in LAB["updates"] if "seconds" not in u]
    assert not bad and LAB["updates"], bad
    ends = LAB["alpha"].endings(LAB["since"], "asked")
    assert ends.keys() == {"Cancelled"}, ends
    again = sum(bool(r["problem"]) for r in figures.rows(evidence("withdrawals.csv")))
    return f"{len(LAB['updates'])} updates, each within {max(u['seconds'] for u in LAB['updates']):.0f} s. {ends['Cancelled']} requests withdrawn, with {again} attempts that failed"


@check("the other tenant has not noticed anything")
def _():
    after = others()
    assert after == LAB["others"], (LAB["others"], after)
    return f"{len(after)} Pods, none replaced or started again"


@check("memory, processor and disk stayed within what the protocol allows")
def _():
    use = resources.summary(figures.rows(evidence("resources.csv")))
    evidence("use.json").write_text(json.dumps(use, indent=1) + "\n")
    grown = {name: LAB["disks"]["after"][name] - size for name, size in LAB["disks"]["before"].items()}
    ours, graphs, free = use["platform's six processes"], use["Prometheus and Grafana"], use["whole computer"]["least_free_mb"]
    share = SECONDS / 86400
    disk, log = grown["this computer's disk"] / 1e9, grown["archive of the journal's log"] / 1e9
    broken = [words for words, bad in ((f"only {free} MB free", free < 2048), (f"the platform's processes need {ours['memory_mb_highest']} MB", ours["memory_mb_highest"] > 512),
                                       (f"Prometheus and Grafana need {graphs['memory_mb_highest']} MB", graphs["memory_mb_highest"] > 1024),
                                       (f"the disk has {disk:.2f} GB more", disk > max(5 * share, 0.3)), (f"the log has {log:.2f} GB more", log > max(share, 0.05))) if bad]
    assert not broken, broken
    return f"at least {free} MB free, six processes with {ours['memory_mb_highest']} MB and {ours['cores']} cores, {disk * 1000:.0f} MB more on the disk"


if __name__ == "__main__":
    main()
