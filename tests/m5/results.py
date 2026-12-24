#!/usr/bin/env python3
"""Writes docs/results.md and its picture from the raw files of the runs that count.

    lab/venv/bin/python -B tests/m5/results.py                       # from docs/results/raw
    lab/venv/bin/python -B tests/m5/results.py --check               # is the page what the raw files say? Part of `make check`
    lab/venv/bin/python -B tests/m5/results.py FOLDER... --to FOLDER # a try with other runs, trials included

Nobody types a number into that page. A run counts if it was started with --purpose campaign. If one was
repeated, the page shows the newest that passed, and the last table names all of them, failed ones too.
"""
import argparse
import datetime
import html
import json
import pathlib
import subprocess
import sys

import figures
from figures import WORST, nearest_rank

ROOT = pathlib.Path(__file__).resolve().parents[2]
PARTS = {"updates": ("5.5", "updates.csv"), "answers": ("5.5", "answers.csv"), "twice": ("5.5", "twice.csv"), "recoveries": ("5.5", "recoveries.csv"), "night": ("5.6", "night.csv"),
         "restore": ("5.3", "clock.csv"), "upgrade": ("5.4", "clock.csv"), "faults": ("5.2", "faults.json"), "scan": ("5.1", "findings.json")}
NAMES = {"updates": "Updates", "answers": "Answers of the API", "twice": "Requests that are sent twice", "recoveries": "Recoveries and scaling", "night": "Eight hours", "restore": "Restore", "upgrade": "Upgrade", "faults": "Faults", "scan": "Parts and known holes"}
COHORTS = {"warm-platform": "Through the platform, image already there", "warm-native": "Plain Kubernetes, image already there",
           "cold-platform": "Through the platform, image to be fetched", "cold-native": "Plain Kubernetes, image to be fetched", "create-platform": "A new app, through the platform"}
CASES = {"leader": "The leading controller is killed during a rollout", "pod": "A Pod of the app is deleted", "worker": "The computer under a Pod is gone without a word",
         "load": "Load for five Pods arrives, and the app has two"}
PROBES = {"night-status": "Read the status of an app", "night-service": "Ask the app itself", "night-acceptance": "Send a change, and withdraw it"}
# The raw files keep the words of the tests. A few of them say too much, or nothing to somebody who does not know the test.
WORDS = {
    "A worker dies between the forge and the journal": "The Git worker dies between the forge and the journal",
    "The disk is full": "There is hardly any room on a disk",
    "the monitoring runs, and a full disk is noticed": "both disks have less room than the limit of 5 GB, and the alert for each of them fires. A disk of 1 GB in memory stood for both, and it was not full",
    "Argo CD's own account cannot write, so switching impersonation off fails closed": "Argo CD writes with the account of the tenant, and its own account is refused. So nothing would get into the cluster if somebody switched that off",
    "b, c and the revoked image are refused as a Pod made by hand, and as an Application": "an image without a signature, one that somebody else has signed and a revoked one are refused, for a Pod made by hand and for an app",
}
# Why a run that counts has failed. The raw files show what happened, and this says what it was.
FAILED = {
    "2026-12-24T17-34-33Z": "It ended in its first second. The platform had been built from a folder with files that no commit had yet, and the test refuses such programs. The code was the same.",
    "2026-12-24T17-35-46Z": "`F08` takes the cluster's API away. In a new cluster, both Pods of the DNS run on the same node as the API, so nobody could look up the app either, and that is another fault. Now the test moves the DNS to other nodes first. What it demands has not changed.",
}


def load(file):
    return json.loads(file.read_text())


def runs(folders, trials):
    """Every run of the campaign, oldest first, and for each part the newest one that has passed."""
    every, best = [], {}
    for folder in folders:
        run = load(folder / "run.json") if (folder / "run.json").exists() else {"check": folder.parent.name, "purpose": "trial", "result": "passed"}
        if run["check"] not in {package for package, _ in PARTS.values()}:            # the `make` checks measure nothing
            continue
        part = next((p for p, (package, file) in PARTS.items() if run["check"] == package and (folder / file).exists()), None)
        if run.get("purpose") != "campaign" and not trials:
            continue
        every.append((folder, run, part))
        if part and run.get("result") == "passed":
            best[part] = folder
    return every, best


def beside_the_portal(files):
    """Which of these files the platform runs, although they do not belong to its portal."""
    return sorted(file for file in files if figures.runs(file) and not file.startswith("internal/portal/"))


def look(best):
    """What the platform runs can change after the runs, as the portal did, which got a new design. Then the page has to say so.
    The public version has a new history without the commits of the runs, so nobody can compare them there."""
    changed, commits = set(), {load(folder / "run.json").get("commit") for folder in best.values()} - {None}
    for commit in commits:
        files = subprocess.run(["git", "diff", "--name-only", commit, "HEAD", "--", *figures.PLATFORM], cwd=ROOT, capture_output=True, text=True, check=True).stdout.splitlines()
        changed |= {file for file in files if figures.runs(file)}
    if commits and not changed:
        return ""
    if other := beside_the_portal(changed):
        return f"**The platform has changed since these runs,** so they do not show how the newest one behaves. These files are different: {', '.join(f'`{file}`' for file in other)}\n"
    return "**These runs used the old look of the portal.** It got a new design afterwards. Of everything that the platform runs, only the portal has changed since." + (" The test with the requests that are sent twice came after that." if "twice" in best else "") + "\n"


def seconds(value):
    if value is None or value == WORST:
        return "none"
    return f"{value * 1000:.0f} ms" if value < 1 else f"{value:.1f} s" if value < 120 else f"{value / 60:.1f} min"


def limit(value):
    """A limit in the unit that seconds() takes for times of this length."""
    return f"{value:g} s" if value < 120 else f"{value / 60:g} min"


def lines(head, body):
    return "\n".join([f"| {' | '.join(head)} |", f"|{' --- |' * len(head)}", *(f"| {' | '.join(str(c) for c in row)} |" for row in body)]) + "\n"


def steps(rows):
    """The median alone would hide that the times come in steps, and that it stands at the end of one."""
    own = sorted(float(r["seconds"]) for r in rows if r["cohort"] == "warm-platform" and r["seconds"])
    slower = [value for value in own if value > nearest_rank(own, 0.5)]
    if not slower:
        return ""
    return (f"The times through the platform come in steps, because it looks at the cluster every five seconds, and Argo CD asks for news every ten. With the image already there, "
            f"{len(own) - len(slower)} of {len(own)} updates took at most {seconds(nearest_rank(own, 0.5))}, and each of the others at least {seconds(slower[0])}. ")


# --- the parts of the page -----------------------------------------------------------------
def updates(folder):
    found, rows = figures.report(folder, trial=True), figures.rows(folder / "updates.csv")
    by, stages = {s["cohort"]: s for s in found["updates"]}, found["stages"]
    # From here on with the limits of the campaign, so that a short run cannot look like a full one.
    by = {name: figures.judged({k: v for k, v in s.items() if k not in ("limit", "broken", "kept")}) for name, s in by.items()}
    limit = lambda s: f"{s['limit']['p95']} s, {'kept' if s['kept'] else 'not kept: ' + '; '.join(s['broken'])}" if "p95" in s["limit"] else "none"
    out = [lines(("Update", "Attempts", "Correct", "Median", "p95", "95% interval of the p95", "Limit for the p95"),
                 [(COHORTS[c], by[c]["attempts"], by[c]["correct"], seconds(by[c]["median"]), seconds(by[c]["p95"]), " to ".join(seconds(v) for v in by[c]["p95_interval"]), limit(by[c])) for c in COHORTS if c in by])]
    if {"warm-platform", "warm-native"} <= by.keys():
        more, argo = by["warm-platform"]["median"] - by["warm-native"]["median"], stages["warm-platform"]["argo"]
        out.append(f"The clock starts when the approved merge is on `main`, and stops when every Pod runs the new release, the app answers with it, and the platform has proved both. With plain Kubernetes, a script applies the same objects at once, and the clock stops when the app answers.\n\n"
                   f"{steps(rows)}So the platform takes {seconds(more)} longer in the median when the image is there. Argo CD needs {seconds(argo)} of that to see the merge: it asks every ten seconds, and the part of it that reads Git gives the same answer again for up to ten more.\n")
    noticed = load(folder / "figures.json").get("noticed", {}) if (folder / "figures.json").exists() else {}
    if noticed:
        asked = {name: n for name, n in noticed.items() if n["requests"]}
        out.append("Meanwhile a client asked both apps five times a second. " + " ".join(f"{'The app on the platform' if name == 'bench' else 'The other one'} left {n['failed']} of {n['requests']:,} requests without a good answer." for name, n in asked.items()) + "\n")
    reconcile = by.get("reconcile")
    if reconcile:
        out.append(f"The controller needed at most {seconds(reconcile['max'])} from the new description of an app to all of its objects (p95 {seconds(reconcile['p95'])}, limit {limit(reconcile)}).\n")
    return "\n".join(out), stages, by, len(rows)


def answers(best):
    folder = best["answers"]
    names = {"status-read": "Read the status of an app, 20 times a second", "acceptance": "Accept a change durably, five clients at once"}
    found = [figures.judged(s) for s in figures.answers(figures.rows(folder / "answers.csv"))]
    out = [lines(("Request", "Attempts", "Correct", "Median", "p95", "Slowest", "Limit for the p95"),
                 [(names[s["cohort"]], f"{s['attempts']:,}", f"{s['correct']:,}", seconds(s["median"]), seconds(s["p95"]), seconds(s["max"]), f"{seconds(s['limit']['p95'])}, {'kept' if s['kept'] else 'not kept: ' + '; '.join(s['broken'])}") for s in found])]
    if (folder / "use.json").exists():
        use = {when: found["platform's six processes"] for when, found in load(folder / "use.json").items()}
        out.append(f"The platform's six processes needed {use['reads']['memory_mb']:.0f} MB of memory and {use['reads']['cores']:.2f} cores while the status was read, and {use['without load']['memory_mb']:.0f} MB and {use['without load']['cores']:.2f} cores when nobody asked for anything (limits 512 MB, and 0.2 cores without load).\n")
    if "twice" in best:
        [s] = [figures.judged(s) for s in figures.answers(figures.rows(best["twice"] / "twice.csv"))]
        out.append(f"{s['attempts']} other requests were sent twice at the same moment, with the same key, and once more after they had been withdrawn. In {s['correct']} of {s['attempts']} cases, all three got the same operation, and the journal had one.\n")
    return "\n".join(out)


def recoveries(folder):
    rows = figures.rows(folder / "recoveries.csv")
    found = {s["cohort"]: figures.judged(s) for s in figures.recoveries(rows)}
    body = []
    for case, words in CASES.items():
        own = [r for r in rows if r["case"] == case]
        if own:
            s = found[case]
            body.append((words, s["attempts"], seconds(s["median"]), seconds(s["max"]), f"{limit(s['limit']['each'])}, {'kept' if s['kept'] else 'not kept: ' + '; '.join(s['broken'])}",
                         f"{sum(int(r['failed']) for r in own):,} of {sum(int(r['requests']) for r in own):,}", seconds(max(float(r["longest_without"]) for r in own))))
    out = [lines(("What happens", "Runs", "Median", "Longest", "Limit for each run", "Requests without a good answer", "Longest time without one"), body)]
    lost = [figures.heard(r["detail"]) for r in rows if r["case"] == "worker"]
    ready, controller, other = [after for after, _ in lost if after is not None], *(sum(part == kind for _, part in lost) for kind in ("controller", "other"))
    if lost:
        out.append("After the loss of a worker, Kubernetes needs a while to notice it, and sends requests to the dead Pods until then. The [known limits](known-limits.md#what-to-know-before-you-rely-on-it) say more about that. The clock stops when the cluster shows the whole app."
                   + (f" The platform itself called it Ready again after {seconds(max(ready))} at most." if ready else "")
                   + (f" In {controller} of the {len(lost)} runs, Argo CD's only controller was on the lost worker. Then the platform said Unknown until that worker was back, because nobody could prove anything." if controller else "")
                   + (f" In {other} of the {len(lost)} runs, the lost worker had another part of Argo CD. Then the platform said Unknown until Kubernetes had replaced it." if other else "") + "\n")
    if (folder / "scaling.csv").exists() and (scaling := figures.rows(folder / "scaling.csv")):
        calm = [float(r["calm"]) for r in scaling if r["case"] == "load"]
        if calm:
            out.append(f"When the load ended, the app was back to two Pods after {seconds(min(calm))} to {seconds(max(calm))}, never had fewer than {min(int(r['fewest']) for r in scaling)}, and left {sum(int(r['failed']) for r in scaling)} requests unanswered. Kubernetes waits five minutes on purpose before it takes a Pod away.\n")
        if any(r["case"] == "blind" for r in scaling):
            out.append("In one more run, the source of the load figures was away for five minutes, once when the load began and once when it ended. The number of Pods stayed as it was, the platform said why, and scaling went on when the figures were back.\n")
    return "\n".join(out)


def night(folder):
    found = [figures.judged(s) for s in figures.night(figures.rows(folder / "night.csv"), load(folder / "scheduled.json"))]
    hours = load(folder / "scheduled.json")["night-status"] / 3600
    out = [lines(("Question", "How often", "Good answers", "Share", "Median", "p95", "Limit"),
                 [(PROBES[s["cohort"]], f"{s['attempts']:,}", f"{s['correct']:,}", f"{s['share']:.3%}", seconds(s["median"]), seconds(s["p95"]), f"99.9%, {'kept' if s['kept'] else 'not kept: ' + '; '.join(s['broken'])}") for s in found])]
    changes = load(folder / "updates.json")
    done = [u["seconds"] for u in changes if "seconds" in u]
    out.append(f"The run took {hours:g} hours. Meanwhile {len(done)} of {len(changes)} approved changes became Ready, the slowest {seconds(max(done))} after its approval.\n")
    if (folder / "use.json").exists():
        use = load(folder / "use.json")
        out.append("This is what the parts needed during that time:\n")
        out.append(lines(("Part", "Memory, average", "Memory, highest", "Processor, average"), [(part[0].upper() + part[1:], f"{u['memory_mb']:.0f} MB", f"{u['memory_mb_highest']:.0f} MB", f"{u['cores']:.2f} cores") for part, u in use.items() if "memory_mb" in u]))
        out.append(f"At least {use['whole computer']['least_free_mb'] / 1024:.1f} GB of memory stayed free.\n")
    if (folder / "disk.json").exists():
        disk = load(folder / "disk.json")
        grown = {name: (disk["after"][name] - size) / 1e6 for name, size in disk["before"].items()}
        out.append(f"The disk of the laptop had {grown["this computer's disk"]:.0f} MB more on it at the end (limit {5000 * hours / 24:,.0f} MB), and the archive of the journal was {grown["archive of the journal's log"]:.0f} MB of that (limit {1000 * hours / 24:.0f} MB). "
                   f"The copies on the second computer grew by {sum(more for name, more in grown.items() if name.startswith('store ')):.0f} MB.\n")
    return "\n".join(out)


def once(best):
    body, words = [], {"restore: work that could be lost": "The lab is lost: how much of the last work the copies do not have", "restore: until a new change is Ready": "The lab is lost: from the beginning of the restore to a new change that is Ready in the new lab",
                       "upgrade: no new requests": "An upgrade: how long nobody can ask for a change"}
    for part in ("restore", "upgrade"):
        for s in figures.spans(figures.rows(best[part] / "clock.csv")) if part in best else []:
            body.append((words[s["what"]], seconds(s["seconds"]), f"{s['limit'] / 60:.0f} min, {'kept' if s['kept'] else 'not kept'}"))
    out = [lines(("What was tried once", "Time", "Limit"), body)]
    if "restore" in best:
        out.append("The cluster, the database, the forge and the registry were lost, and came back from the copies on a second computer. Two things were kept: the folder `lab/secrets`, which no copy holds, "
                   "and the data of Keycloak, which stands for a sign-in service that a company has anyway. The restore ran on the same laptop, which still had the tools and the images of the services. "
                   "On another computer, the time for installing and downloading them comes on top.\n")
    if "upgrade" in best and (best["upgrade"] / "answers.json").exists():
        asked = load(best["upgrade"] / "answers.json")
        out.append(f"During the upgrade no Pod of an app was replaced, and a client left {sum(a['failed'] for a in asked.values())} of {sum(a['requests'] for a in asked.values()):,} requests to the apps without a good answer. "
                   "The older version had no pause and no copies yet, so the first two commands of the [page about upgrades](runbooks/upgrade.md) could not be tried. In a later upgrade, the pause begins earlier, and its time comes on top.\n")
    return "\n".join(out)


def test_of(check):
    """The file with this check, for example "2.6: after a change outside the platform nothing merges, until ..."."""
    package, text = check.split(": ", 1)
    if package == "5.2":                                                              # that test takes the names of its checks out of a table
        return pathlib.Path("tests/m5/m5_02_faults.py")
    for file in (*sorted((ROOT / "tests").glob("m*/*.py")), *sorted((ROOT / "contracts" / "tests").glob("*.py"))):
        if f'@check("{text}")' in file.read_text(encoding="utf-8"):
            return file.relative_to(ROOT)
    raise LookupError(f"no test has the check: {text}")


def faults(folder):
    body = []
    for fault, f in load(folder / "faults.json").items():
        checks = [text.split(": ", 1)[1] for text in f["checks"]]
        tests = dict.fromkeys(f"[{file.stem}](../{file})" for file in map(test_of, f["checks"]))
        body.append((fault, WORDS.get(f["what"], f["what"]), "<br>".join(WORDS.get(text, text) for text in checks), "<br>".join(tests)))
    return lines(("", "What goes wrong", "What was checked", "Test"), body)


def scan(folder):
    found, lists = load(folder / "findings.json"), sorted((folder / "parts").glob("*.spdx.json"))
    programs = {file.name.removesuffix(".spdx.json") for file in lists}
    parts = {p["name"] for file in lists for p in load(file)["packages"]} - programs                 # each list names its own program too
    images = sum(name.startswith("image-of-") for name in programs)
    serious = sum(hole["severity"] in ("High", "Critical") for hole in found.values())
    return (f"`make scan` has listed the parts of {len(programs) - images} programs{" and of the controller's image" if images else ""}, {len(parts)} in all, and compared them with the public databases. It found {f"{len(found)} known holes, {serious} of them serious" if found else "no known hole"}. "
            f"[Known holes](known-holes.md) has the decision about each one that was ever found.\n")


# --- the picture ---------------------------------------------------------------------------
STAGES = (("Argo CD sees the merge", "#257de0"), ("The objects are in the cluster", "#f47230"), ("All new Pods serve", "#00b894"), ("The platform has proved it", "#f2a600"))
ROWS = (("warm-platform", "Through the platform", "image already there"), ("warm-native", "Plain Kubernetes", "image already there"), ("cold-platform", "Through the platform", "image to be fetched"), ("cold-native", "Plain Kubernetes", "image to be fetched"))


def picture(stages, by):
    """A bar for each kind of update, in the median, with one piece for each stage."""
    shown = [r for r in ROWS if r[0] in stages]
    width, left, top, step, thick, right = 860, 190, 74, 46, 20, 150
    longest = max(by[c]["median"] for c, _, _ in shown)
    tick = next(t for t in (1, 2, 5, 10, 20, 30, 60) if longest / t <= 6)
    end = tick * (int(longest / tick) + 1)
    x = lambda s: left + s / end * (width - left - right)
    height = top + step * len(shown) + 34
    ink, soft, grid = "#191919", "#666666", "#e4e4e4"
    out = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {width} {height}" width="{width}" height="{height}" role="img" aria-labelledby="t" font-family="system-ui, -apple-system, Segoe UI, Helvetica, Arial, sans-serif" font-size="13">',
           '<title id="t">Where the time of an update goes, from the approved merge, in the median</title>', f'<rect width="{width}" height="{height}" fill="#ffffff"/>',
           f'<text x="16" y="24" font-size="15" font-weight="600" fill="{ink}">Where the time of an update goes, from the approved merge</text>']
    at = 16
    for name, color in STAGES:
        out += [f'<rect x="{at}" y="39" width="10" height="10" rx="2" fill="{color}"/>', f'<text x="{at + 16}" y="48" fill="{soft}">{name}</text>']
        at += 34 + sum(3.8 if c in "ijlt. " else 11 if c in "mwMW" else 7.6 for c in name)
    for t in range(0, end + 1, tick):
        out += [f'<line x1="{x(t):.1f}" x2="{x(t):.1f}" y1="{top - 6}" y2="{height - 30}" stroke="{grid}"/>', f'<text x="{x(t):.1f}" y="{height - 12}" text-anchor="middle" fill="{soft}">{t} s</text>']
    for number, (cohort, who, how) in enumerate(shown):
        y, s = top + number * step + 4, stages[cohort]
        # Plain Kubernetes proves nothing. Its last piece ends with the first answer of the new version.
        marks = [s["argo"], s["applied"], s["pods"], by[cohort]["median"]] if "platform" in cohort else [0, 0, by[cohort]["median"]]
        out += [f'<text x="{left - 14}" y="{y + 8}" text-anchor="end" fill="{ink}">{who}</text>', f'<text x="{left - 14}" y="{y + 23}" text-anchor="end" fill="{soft}" font-size="12">{how}</text>']
        begin, pieces = 0.0, []
        for (name, color), until in zip(STAGES, marks):
            until = max(begin, until)
            if until - begin > 0.02 * end / 10:
                pieces.append((name, color, begin, until))
            begin = until
        for place, (name, color, one, two) in enumerate(pieces):
            a, b, last = x(one) + (1 if place else 0), x(two) - (1 if place < len(pieces) - 1 else 0), place == len(pieces) - 1
            path = f"M{a:.1f} {y}H{b - 4:.1f}a4 4 0 0 1 4 4V{y + thick - 4}a4 4 0 0 1 -4 4H{a:.1f}Z" if last and b - a > 5 else f"M{a:.1f} {y}H{max(b, a + 1):.1f}V{y + thick}H{a:.1f}Z"
            out.append(f'<path d="{path}" fill="{color}"><title>{html.escape(f"{who}, {how}. {name}: {two - one:.1f} s")}</title></path>')
        out += [f'<text x="{x(marks[-1]) + 8:.1f}" y="{y + 15}" fill="{ink}" stroke="#ffffff" stroke-width="4" paint-order="stroke"><tspan font-weight="600">{by[cohort]["median"]:.1f} s</tspan><tspan fill="{soft}" dx="8">p95 {by[cohort]["p95"]:.1f} s</tspan></text>']
    return "\n".join(out + ["</svg>"]) + "\n"


# --- the page ------------------------------------------------------------------------------
def page(folders, trials=False, link=None):
    """(the text of docs/results.md, the picture or None)"""
    every, best = runs(folders, trials)
    begun = sorted(datetime.datetime.fromisoformat(run["started_at"].replace("Z", "+00:00")) for _, run, _ in every if "started_at" in run)
    days = list(dict.fromkeys(f"{d.day} {d:%B %Y}" for d in (begun[0], begun[-1]))) if begun else ["a day without a date"]
    out, chart = ["# Results\n", "<!-- tests/m5/results.py writes this page from the raw files of the runs. Nobody changes a number here by hand. -->\n",
                  f"These are measurements on one laptop, {'on ' + days[0] if len(days) == 1 else 'from ' + ' to '.join(days)}. The [measurement protocol](measurement-protocol.md) was fixed before the first run that counts: what is measured, how often, and which limits hold. "
                  "A script computes every number on this page from the raw files, and an attempt that failed counts as slower than every other one.\n"], None
    if trials:
        out.append("**These are trials. Their numbers count for nothing.**\n")
    elif said := look(best):
        out.append(said)
    if "updates" in best:
        text, stages, by, _ = updates(best["updates"])
        chart = picture(stages, by)
        out += ["## From the approval to the running version\n", "![A bar for each kind of update shows where its time goes](results/updates.svg)\n", text]
    if "answers" in best:
        out += ["## Answers of the API\n", answers(best)]
    for part, title in (("recoveries", "When something breaks"), ("night", "Eight hours of one night")):
        if part in best:
            out += [f"## {title}\n", {"recoveries": recoveries, "night": night}[part](best[part])]
    if {"restore", "upgrade"} & best.keys():
        out += ["## After the loss of the lab, and during an upgrade\n", once(best)]
    if "faults" in best:
        out += ["## 28 faults\n", "Each fault was caused once with the final code, and every check in the table has passed. The last column says which test it is.\n", faults(best["faults"]),
                "The [protocol](measurement-protocol.md#7-cases-that-have-to-succeed-every-time) names three more cases. They are tests of their own, and have passed with the same code: "
                "a merge against a withdrawal and two merges at once in [m0_05_races](../tests/m0/m0_05_races.py), a new installation in [m4_04_rehearsal](../tests/m4/m4_04_rehearsal.py), "
                "and every critical alert in [m4_01_alerts](../tests/m4/m4_01_alerts.py) and [m4_05_backups](../tests/m4/m4_05_backups.py).\n"]
    if "scan" in best:
        out += ["## Known holes in the parts\n", scan(best["scan"])]
    if link:
        out += ["## The runs\n", "Every run that counts is here, with the raw files that this page needs.\n",
                lines(("Run", "What", "Result"), [(f"[{folder.name}]({link}/{folder.parent.name}/{folder.name})", NAMES.get(part) or f"{next(NAMES[p] for p, (package, _) in PARTS.items() if package == run['check'])}, without any figures", run["result"]) for folder, run, part in every])]
        if broken := [folder.name for folder, run, _ in every if run["result"] != "passed"]:
            out += ["Why the ones that failed have failed:\n", "\n".join(f"- **{name}:** {FAILED.get(name, 'Nobody has written that down yet.')}" for name in broken) + "\n"]
    return "\n".join(out).rstrip() + "\n", chart


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("folders", nargs="*", type=pathlib.Path)
    p.add_argument("--to", type=pathlib.Path, default=ROOT / "docs")
    p.add_argument("--check", action="store_true")
    options = p.parse_args()
    folders = options.folders or sorted((ROOT / "docs" / "results" / "raw").glob("*/*Z"), key=lambda f: f.name)
    text, chart = page(folders, trials=bool(options.folders), link=None if options.folders else "results/raw")
    files = {options.to / "results.md": text, **({options.to / "results" / "updates.svg": chart} if chart else {})}
    if options.check:
        if not (options.to / "results.md").exists():
            print("There are no results yet.")
            return
        wrong = [str(file) for file, content in files.items() if not file.exists() or file.read_text() != content]
        sys.exit(f"The raw files say something else than {', '.join(wrong)}. Run tests/m5/results.py." if wrong else 0)
    for file, content in files.items():
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(content)
        print(f"wrote {file}")


if __name__ == "__main__":
    main()
