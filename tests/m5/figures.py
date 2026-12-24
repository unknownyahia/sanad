#!/usr/bin/env python3
"""Every published number of M5, computed from the raw files, and the limits that it has to keep.

    lab/venv/bin/python -B tests/m5/figures.py FOLDER...      # the evidence folders of the runs

The limits and the counts are those of docs/measurement-protocol.md, and test_figures.py compares
them with its tables. Each function takes the lines of a raw file, so a reviewer can repeat every
number without the lab. A trial has fewer attempts than the protocol wants. Its numbers are
computed in the same way, but the summary says that they count for nothing.
"""
import csv
import datetime
import json
import math
import pathlib
import random
import re
import statistics
import sys

SEED = 20261222
# Everything that the platform runs: its programs with the files that are built into them, the journal's schema and
# the files for the cluster. Tests and documents do not count. bench.code() makes one number of it.
PLATFORM = ("cmd", "internal", "migrations", "contracts/files.go", "contracts/openapi.yaml", "contracts/forge-rule.json", "deploy/base",
            "deploy/local/compose.yaml", "deploy/monitoring", "scripts/platform.sh", "go.mod", "go.sum")


def runs(file):
    return "_test.go" not in file and "/testdata/" not in file and "cmd/fixture-service" not in file


WORST = math.inf                                    # an attempt that failed is slower than every other

# One line for each promise: how many attempts there have to be, how many of them have to be correct, and the limit
# for the p95 or for every single one, in seconds. good is the share of probes that have to be good.
LIMITS = {
    "warm-platform": {"attempts": 30, "correct": 30, "p95": 120},
    "cold-platform": {"attempts": 30, "correct": 30, "p95": 240},
    "warm-native": {"attempts": 30},
    "cold-native": {"attempts": 30},
    "create-platform": {"attempts": 10},
    "reconcile": {"attempts": 60, "p95": 30},
    "status-read": {"attempts": 12000, "p95": 0.300},
    "acceptance": {"attempts": 200, "p95": 0.500},
    "twice": {"attempts": 100, "correct": 100},
    "leader": {"attempts": 5, "each": 60},
    "pod": {"attempts": 5, "each": 60},
    "worker": {"attempts": 3, "each": 420},
    "load": {"attempts": 5, "each": 180},
    "night-status": {"attempts": 28800, "good": 0.999},
    "night-service": {"attempts": 28800, "good": 0.999},
    "night-acceptance": {"attempts": 480, "good": 0.999},
}

# What happens once: from which mark of clock.csv to which one, and the longest time that it may take.
SPANS = {
    "restore: work that could be lost": ("the recovery point", "the loss", 15 * 60),
    "restore: until a new change is Ready": ("the restore begins", "the new change is Ready", 60 * 60),
    "upgrade: no new requests": ("the last request before", "the first request after", 10 * 60),
}


def nearest_rank(values, part):
    """The smallest value that is not less than this part of all values. The p95 of 100 values is the 95th smallest."""
    ordered = sorted(values)
    return ordered[max(1, math.ceil(part * len(ordered))) - 1]


def interval(values, part=0.95, samples=10_000, seed=SEED):
    """A 95% interval for this percentile, from bootstrap samples."""
    chance, n = random.Random(seed), len(values)
    found = sorted(nearest_rank(chance.choices(values, k=n), part) for _ in range(samples))
    return nearest_rank(found, 0.025), nearest_rank(found, 0.975)


def number(text):
    return float(text) if text not in ("", None) else None


def summary(name, seconds):
    """seconds holds one value for each attempt that has started, and None for one that failed."""
    values = [WORST if s is None else s for s in seconds]
    good = [s for s in seconds if s is not None]
    out = {"cohort": name, "attempts": len(values), "correct": len(good), "failed": len(values) - len(good)}
    if values:
        out |= {"median": nearest_rank(values, 0.5), "p95": nearest_rank(values, 0.95), "max": max(values), "p95_interval": interval(values)}
    if good:
        out["mean_of_correct"] = statistics.fmean(good)
    return out


def judged(found, trial=False):
    """Adds what the protocol wants, and whether the numbers keep it. A trial is shorter, so its number of attempts does not matter."""
    limit = LIMITS.get(found["cohort"], {})
    wanted = found["attempts"] if trial else limit.get("attempts", 0)
    broken = []
    if found["attempts"] < wanted:
        broken.append(f"only {found['attempts']} of {wanted} attempts")
    if "correct" in limit and found["failed"] > limit["attempts"] - limit["correct"]:
        broken.append(f"{found['failed']} are not correct")
    if "p95" in limit and found.get("p95", WORST) > limit["p95"]:
        broken.append(f"the p95 is {found.get('p95', WORST):.3f} s and not at most {limit['p95']} s")
    if "each" in limit and found.get("max", WORST) > limit["each"]:
        broken.append(f"one took {found.get('max', WORST):.1f} s and not at most {limit['each']} s")
    if "good" in limit and found["correct"] < math.ceil(round(limit["good"] * max(found["attempts"], wanted), 6)):
        broken.append(f"{found['failed']} are bad, which is more than {1 - limit['good']:.1%}")
    return found | {"limit": limit, "broken": broken, "kept": not broken}


# --- the raw files -------------------------------------------------------------------------
def rows(file):
    with open(file, newline="") as text:
        return list(csv.DictReader(text))


def updates(lines):
    """From the approved merge to Ready. updates.csv has one line for each attempt that has started."""
    out = [summary(cohort, [number(r["seconds"]) if r["correct"] == "yes" else None for r in lines if r["cohort"] == cohort]) for cohort in dict.fromkeys(r["cohort"] for r in lines)]
    platform = [r for r in lines if r["cohort"] in ("warm-platform", "cold-platform")]
    if platform:
        out.append(summary("reconcile", [number(r["reconcile"]) for r in platform]))
    return out


def stages(lines):
    """Where the time of an update goes, as the median of each stage in each cohort."""
    names = ("argo", "spec", "applied", "pods", "ready", "seconds")
    out = {}
    for cohort in dict.fromkeys(r["cohort"] for r in lines):
        good = [r for r in lines if r["cohort"] == cohort and r["correct"] == "yes"]
        out[cohort] = {name: nearest_rank([number(r[name]) for r in good if number(r[name]) is not None], 0.5) for name in names if any(number(r.get(name)) is not None for r in good)}
    return out


def answers(lines):
    """Answers of the API. A refusal because of a rate limit is no answer, and is listed by itself."""
    out = []
    for cohort in dict.fromkeys(r["cohort"] for r in lines):
        own = [r for r in lines if r["cohort"] == cohort and r["counted"] == "yes"]
        limited = [r for r in own if r["status"] == "429"]
        out.append(summary(cohort, [number(r["seconds"]) if r["correct"] == "yes" else None for r in own if r["status"] != "429"]) | {"rate_limited": len(limited)})
    return out


def recoveries(lines):
    """Faults and scaling. Every single run has to stay within its limit."""
    return [summary(case, [number(r["seconds"]) if r["correct"] == "yes" else None for r in lines if r["case"] == case]) for case in dict.fromkeys(r["case"] for r in lines) if case in LIMITS]


def night(lines, scheduled):
    """The probes of the long run. scheduled says how many there had to be of each. One that is missing is bad."""
    out = []
    for cohort, count in scheduled.items():
        own = [r for r in lines if r["cohort"] == cohort]
        right = sum(r["correct"] == "yes" for r in own)
        values = [number(r["seconds"]) if r["correct"] == "yes" else WORST for r in own] + [WORST] * (count - len(own))
        out.append({"cohort": cohort, "attempts": count, "correct": right, "failed": count - right, "missing": count - len(own), "share": right / count,
                    "median": nearest_rank(values, 0.5), "p95": nearest_rank(values, 0.95), "max": max(values)})
    return out


def spans(lines):
    """The restore and the upgrade, in seconds. A mark that comes from a report has only a time of day."""
    at, out = {r["mark"]: r for r in lines}, []
    for what, (begin, end, limit) in SPANS.items():
        if begin in at and end in at:
            one, two = at[begin], at[end]
            if one["seconds"] and two["seconds"]:
                seconds = number(two["seconds"]) - number(one["seconds"])
            else:
                seconds = (datetime.datetime.fromisoformat(two["time"]) - datetime.datetime.fromisoformat(one["time"])).total_seconds()
            out.append({"what": what, "seconds": seconds, "limit": limit, "kept": 0 <= seconds <= limit})
    return out


def gaps(answers, slow=1.0):
    """What somebody who uses the app has noticed: failed and slow answers, and the longest time without a good one.
    answers are (due, done, good), in seconds."""
    own = sorted(answers)
    if not own:
        return {"requests": 0}
    longest, last = 0.0, own[0][0]
    for _, done, fine in sorted(own, key=lambda a: a[1]):
        if fine:
            longest, last = max(longest, done - last), max(last, done)
    longest = max(longest, own[-1][0] - last)
    return {"requests": len(own), "failed": sum(not fine for _, _, fine in own), "slow": sum(fine and done - due > slow for due, done, fine in own), "longest_without": round(longest, 3)}


def first_of_five(times):
    """The first of five good probes in a row. times holds (seconds, good) in order."""
    row = []
    for t, good in times:
        row = [*row, t] if good else []
        if len(row) == 5:
            return row[0]
    return None


def told(node, gone, argo, noticed, ready, said):
    """The sentence for recoveries.csv about a lost worker: how many Pods of the app and which parts of Argo CD it had,
    and after how many seconds the platform stopped to call the app Ready and began again. heard() reads it."""
    return (f"{node} with {gone} Pod{'s' * (gone > 1)} of the app{', and with ' + ', '.join(argo) if argo else ''}. The platform "
            + (f"stopped calling it Ready after {noticed:.1f} s, and " if noticed is not None else "")
            + (f"called it Ready again after {ready:.1f} s" if ready is not None else f"said at the end: {said}"))


def heard(sentence):
    """(seconds until the platform called the app Ready again, or None; which part of Argo CD the worker had: its "controller", an "other" one, or None)"""
    ready = re.search(r"called it Ready again after ([\d.]+) s", sentence)
    return float(ready[1]) if ready else None, "controller" if "argocd-application-controller" in sentence else "other" if "argocd-" in sentence else None


# --- the report ----------------------------------------------------------------------------
def report(folder, trial=False):
    """What one evidence folder says, as {name: summary}."""
    out, there = {}, lambda name: (folder / name).exists()
    if there("updates.csv"):
        out["updates"], out["stages"] = [judged(s, trial) for s in updates(rows(folder / "updates.csv"))], stages(rows(folder / "updates.csv"))
    if there("answers.csv"):
        out["answers"] = [judged(s, trial) for s in answers(rows(folder / "answers.csv"))]
    if there("twice.csv"):
        out["twice"] = [judged(s, trial) for s in answers(rows(folder / "twice.csv"))]
    if there("recoveries.csv"):
        out["recoveries"] = [judged(s, trial) for s in recoveries(rows(folder / "recoveries.csv"))]
    if there("night.csv"):
        out["night"] = [judged(s, trial) for s in night(rows(folder / "night.csv"), json.loads((folder / "scheduled.json").read_text()))]
    if there("clock.csv"):
        out["spans"] = spans(rows(folder / "clock.csv"))
    return out


def table(found):
    """The same for people."""
    lines = ["| What | Attempts | Correct | Median | p95 | 95% interval of the p95 | Longest | Kept |", "| --- | --- | --- | --- | --- | --- | --- | --- |"]
    show = lambda s: "none" if s is None else "failed" if s == WORST else f"{s * 1000:.0f} ms" if s < 1 else f"{s:.1f} s"
    for s in found:
        low, high = s.get("p95_interval", (None, None))
        kept = "no limit" if not {"p95", "each", "good", "correct"} & s["limit"].keys() else "yes" if s["kept"] else "; ".join(s["broken"])
        lines.append(f"| {s['cohort']} | {s['attempts']} | {s['correct']} | {show(s.get('median'))} | {show(s.get('p95'))} | {show(low)} to {show(high)} | {show(s.get('max'))} | {kept} |")
    return "\n".join(lines)


def main():
    if not sys.argv[1:]:
        sys.exit(__doc__)
    for name in sys.argv[1:]:
        folder = pathlib.Path(name)
        run = json.loads((folder / "run.json").read_text()) if (folder / "run.json").exists() else {}
        trial = run.get("purpose") != "campaign"
        found = report(folder, trial)
        print(f"## {folder}\n")
        if trial:
            print("This was a trial. Its numbers count for nothing.\n")
        for part, content in found.items():
            if part == "spans":
                print("| What | Time | Limit | Kept |\n| --- | --- | --- | --- |")
                print("\n".join(f"| {s['what']} | {s['seconds'] / 60:.1f} min | {s['limit'] / 60:.0f} min | {'yes' if s['kept'] else 'no'} |" for s in content), end="\n\n")
            else:
                print(table(content) if part != "stages" else json.dumps(content, indent=1), end="\n\n")


if __name__ == "__main__":
    main()
