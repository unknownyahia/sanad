#!/usr/bin/env python3
"""The alert rules on invented figures (package 4.1).

promtool, which comes with Prometheus, runs the rules of deploy/monitoring on half an hour of
figures in a moment. So this check can show for every alert after how long it fires, that it ends,
and what happens when its figures are missing. m4_01_alerts.py then causes the critical ones for
real.

Needs Docker. It touches neither the lab nor the network.
"""
import json
import pathlib
import re
import sys
import tempfile

import yaml

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1] / "m0"))
import lib                                                          # noqa: E402
from lib import ROOT, check, evidence, run                          # noqa: E402

MONITORING = ROOT / "deploy" / "monitoring"
RULES = {r["alert"]: r for g in yaml.safe_load((MONITORING / "rules.yml").read_text())["groups"] for r in g["rules"]}
STEP, BREAKS, HEALS, END = 15, 600, 1800, 2700                      # seconds
LABELS = ("alertname", "process", "service", "loop", "tenant", "state", "figures", "part", "place", "copy")
DAY = 24 * 3600


def flat(value):
    """A figure that stays the same."""
    return lambda t: value


def clock(t):
    """The time of the last round, for a loop that works."""
    return t


def stops(t):
    """The same for a loop that stands still while something is broken."""
    return t if t < BREAKS or t >= HEALS else BREAKS


def broken(value, healthy=0):
    return lambda t: value if BREAKS <= t < HEALS else healthy


def grows(t):
    """An age that grows while something is broken."""
    return t - BREAKS if BREAKS <= t < HEALS else 0


def counts(each, before=0):
    """A counter that grows by so much with every step while something is broken."""
    def value(t):
        good, bad = min(t, BREAKS) + max(t - HEALS, 0), min(max(t - BREAKS, 0), HEALS - BREAKS)
        return round((good * before + bad * each) / STEP, 2)
    return value


def gone(figure):
    """Its series ends when something breaks, as it does when nobody can read it."""
    return lambda t: None if BREAKS <= t < HEALS else figure(t)


PROCESSES = ("platform-api", "git-worker", "merge-service", "status-observer", "backup", "portal")
SERVICES = ("platform-api", "forge", "registry", "sign-in", "cluster", "database")
STATES = ("Accepted", "PreparingChange", "AwaitingApproval", "Merging", "ReconciliationRequired", "Approved", "Syncing", "Progressing", "Blocked", "ObservationUnknown")
LOOPS = {("git-worker", "jobs", ""), ("merge-service", "tenants", ""), ("merge-service", "images", ""), ("merge-service", "copies", ""), ("merge-service", "orders", ""), ("status-observer", "tenants", ""), ("backup", "log", ""), ("backup", "daily", ""),
         *((p, loop, t) for t in ("alpha", "beta") for p, loop in (("merge-service", "repository"), ("merge-service", "lifecycles"), ("status-observer", "apps")))}


def series(metric, /, **labels):
    return metric + "{" + ",".join(f'{k}="{v}"' for k, v in labels.items()) + "}"


def up(job, **labels):
    return series("up", job=job, **labels)


def probe(service):
    return series("probe_success", job="services", service=service)


def loop(process, name, tenant=""):
    return series("sanad_loop_finished_timestamp_seconds", job="platform", process=process, loop=name, tenant=tenant)


def answers(outcome):
    return series("sanad_api_answers_total", job="platform", process="platform-api", route="GET /v1/tenants", outcome=outcome)


def figure(metric, /, **labels):
    """One of the journal's figures, which the observer shows."""
    return series("sanad_" + metric, job="platform", process="status-observer", **labels)


def copy(metric, /, **labels):
    """One of the figures of the backup process."""
    return series("sanad_" + metric, job="platform", process="backup", **labels)


ERRORS = series("controller_runtime_reconcile_errors_total", job="controller", pod="c1", controller="application")
LEADS = series("leader_election_master_status", job="controller", pod="c1", name="application-controller")

# A platform on which nothing is wrong, although a lot is going on.
HEALTHY = {
    **{up("platform", process=p): flat(1) for p in PROCESSES}, **{up("controller", pod=p): flat(1) for p in ("c1", "c2")},
    **{up("services", service=s): flat(1) for s in SERVICES}, **{probe(s): flat(1) for s in SERVICES},
    **{up("monitoring", part=p): flat(1) for p in ("prometheus", "alertmanager", "probes", "grafana")},
    LEADS: flat(1), LEADS.replace("c1", "c2"): flat(0), ERRORS: flat(3),                                      # three from long ago
    answers("ok"): counts(10, 10), answers("internal_error"): flat(0), answers("dependency_unavailable"): flat(0), answers("restricted_mode"): counts(4, 4),
    **{loop(*key): clock for key in LOOPS},
    series("sanad_portal_answers_total", job="platform", process="portal", route="GET /admin", status="200"): counts(1, 1),
    figure("write_mode", mode="open"): flat(1), figure("write_mode", mode="restricted"): flat(0), figure("write_mode", mode="recovery"): flat(0),
    **{figure("operation_state_age_seconds", state=s): flat(0) for s in STATES},
    figure("operation_state_age_seconds", state="AwaitingApproval"): lambda t: 50_000 + t,                     # a review can take days
    **{figure("main_changed_outside", tenant=t): flat(0) for t in ("alpha", "beta")},
    figure("emergency_access_until_timestamp_seconds", tenant="beta"): flat(END + 600),                         # somebody has it, and its time is not over
    figure("oldest_write_transaction_seconds"): flat(0.2), figure("unfinished_release_age_seconds"): flat(20),
    figure("apps", tenant="alpha", status="Ready", reason=""): flat(3),
    figure("apps", tenant="beta", status="Progressing", reason=""): flat(1),                                    # the autoscaler has added Pods
    **{copy("backup_log_until_timestamp_seconds", place=p): clock for p in ("database", "store")},
    **{copy("backup_newest_timestamp_seconds", copy=c): flat(HEALS - DAY - 600) for c in ("journal", "forge")},  # the next one is about to be made
    copy("backup_log_files_missing"): flat(0), copy("backup_stands_still", service="forge"): flat(0),
    **{copy("free_bytes", place=p): flat(b) for p, b in (("disk of this computer", 9e11), ("disk of the recovery store", 1e10), ("memory of this computer", 4e9))},
}


def those(pattern):
    """What is healthy otherwise, and ends now: every series whose text fits the pattern."""
    found = {name: gone(value) for name, value in HEALTHY.items() if re.search(pattern, name)}
    assert found, pattern
    return found


def shown_by(process):
    return f'^sanad_.*process="{process}"'


def silent(process):
    """What Prometheus sees when a process ends: it does not answer, and all its series end."""
    return {**those(shown_by(process)), up("platform", process=process): broken(0, 1)}


# The backup process stops the forge, and says so. This is as long as a copy can take: ten minutes,
# half a minute until the forge has stopped, and one until it answers again.
COPY = 690


def copied(value, otherwise):
    return lambda t: value if BREAKS <= t < BREAKS + COPY else otherwise


COPIED = {probe("forge"): copied(0, 1), copy("backup_stands_still", service="forge"): copied(1, 0)}

# What breaks, which alerts follow, and after how many seconds each of them fires.
CASES = {
    "a process ends": (silent("git-worker"), {"ProcessDown process=git-worker": 60}),
    "both replicas of the controller stop": ({**those('job="controller"')}, {"ControllerDown": 60, "FiguresMissing figures=of the controller": 120}),
    "one replica of the controller stops": ({up("controller", pod="c2"): broken(0, 1)}, {"ControllerWithoutReserve": 600}),
    "the forge does not answer": ({probe("forge"): broken(0, 1)}, {"ServiceAway service=forge": 60}),
    "the database takes connections and gives no answer, so the API is not ready": ({probe("platform-api"): broken(0, 1)}, {"ServiceAway service=platform-api": 60}),
    "Docker hangs while it starts the forge after its copy": ({probe("forge"): broken(0, 1), copy("backup_stands_still", service="forge"): broken(1)}, {"StandstillTooLong service=forge": 720}),
    "the API fails": ({answers("ok"): counts(0, 10), answers("dependency_unavailable"): counts(2)}, {"ApiFailing": 150}),
    "a loop fails for one tenant": ({loop("merge-service", "repository", "beta"): stops}, {"WorkFails process=merge-service loop=repository tenant=beta": 195}),
    "an image is not revoked yet": ({loop("merge-service", "orders"): stops}, {"WorkFails process=merge-service loop=orders": 195}),
    "a merge is not recorded": ({figure("operation_state_age_seconds", state="Approved"): grows}, {"OperationStuck state=Approved": 315}),
    "a request gets no proposal": ({figure("operation_state_age_seconds", state="Accepted"): grows}, {"OperationStuck state=Accepted": 315}),
    "a merge has no clear end": ({figure("operation_state_age_seconds", state="ReconciliationRequired"): grows}, {"MergeUnresolved state=ReconciliationRequired": 315}),
    "a release does not finish": ({figure("unfinished_release_age_seconds"): grows}, {"ReleaseUnfinished": 615}),
    "the controller fails again and again": ({ERRORS: counts(0.34)}, {"ReconcileErrors": 315}),
    "somebody changes main": ({figure("main_changed_outside", tenant="beta"): broken(1)}, {"MainChangedOutside tenant=beta": 0}),
    "an emergency access outlives its time": ({figure("emergency_access_until_timestamp_seconds", tenant="alpha"): broken(BREAKS, None)}, {"EmergencyAccessOverdue tenant=alpha": 75}),
    "writes are stopped": ({figure("write_mode", mode="open"): broken(0, 1), figure("write_mode", mode="restricted"): broken(1),
                            figure("operation_state_age_seconds", state="Accepted"): grows}, {"WritesStopped": 60}),   # and a request that waits is no surprise then
    "the recovery store is away": ({loop("merge-service", "images"): stops, loop("merge-service", "lifecycles", "alpha"): stops},
                                   {"RecordsNotCompared process=merge-service loop=images": 915, "RecordsNotCompared process=merge-service loop=lifecycles tenant=alpha": 915}),
    "somebody forgets a transaction": ({figure("oldest_write_transaction_seconds"): grows}, {"AuditTrailHeld": 135}),
    "an app loses Pods": ({figure("apps", tenant="alpha", status="Degraded", reason="not_healthy"): broken(1, None)}, {"AppDegraded tenant=alpha": 180}),
    "nobody sees an app": ({figure("apps", tenant="alpha", status="Unknown", reason="observation_stale"): broken(2, None)}, {"StatusUnknown tenant=alpha": 120}),
    "metrics-server is away": ({figure("apps", tenant="beta", status="Ready", reason="metrics_unavailable"): broken(1, None)}, {"AutoscalerBlind tenant=beta": 120}),
    "no file of the log reaches the store": ({copy("backup_log_until_timestamp_seconds", place="store"): stops}, {"JournalCopyLate place=store": 315}),
    "no daily copy of the forge is made": ({copy("backup_newest_timestamp_seconds", copy="forge"): lambda t: BREAKS - 26 * 3600 if t < HEALS else HEALS}, {"CopyMissing copy=forge": 315}),
    "somebody deletes a file of the log in the store": ({copy("backup_log_files_missing"): broken(2)}, {"LogGap": 0}),
    "the disk of the store fills up": ({copy("free_bytes", place="disk of the recovery store"): broken(4e9, 1e10)}, {"RoomLow place=disk of the recovery store": 60}),
    "a large build takes the memory": ({copy("free_bytes", place="memory of this computer"): broken(5e8, 4e9)}, {"MemoryLow": 300}),
    "the dashboards are away": ({up("monitoring", part="grafana"): broken(0, 1)}, {"MonitoringPartDown part=grafana": 120}),
}

# Every source of figures: which ones it gives, what else changes when it gives none, and which
# alerts follow.
JOURNAL = r'^sanad_(?!loop|api).*process="status-observer"'
SOURCES = {
    "the status observer has ended": (shown_by("status-observer"), silent("status-observer"), {"ProcessDown process=status-observer": 60, "FiguresMissing figures=of the journal": 120}),
    "the observer runs, and cannot read the journal": (JOURNAL, those(JOURNAL), {"FiguresMissing figures=of the journal": 120}),
    "the API has ended": (shown_by("platform-api"), {**silent("platform-api"), probe("platform-api"): broken(0, 1)},
                          {"ProcessDown process=platform-api": 60, "ServiceAway service=platform-api": 60, "FiguresMissing figures=of the API": 120}),
    "the Git worker has ended": (shown_by("git-worker"), silent("git-worker"), {"ProcessDown process=git-worker": 60}),
    "the merge service has ended": (shown_by("merge-service"), silent("merge-service"), {"ProcessDown process=merge-service": 60}),
    "the portal has ended": (shown_by("portal"), silent("portal"), {"ProcessDown process=portal": 60}),
    "the backup process has ended": (shown_by("backup"), silent("backup"), {"ProcessDown process=backup": 60, "FiguresMissing figures=of the copies": 120}),
    "the whole platform has ended": ("^sanad_", {k: v for p in PROCESSES for k, v in silent(p).items()} | {probe("platform-api"): broken(0, 1)},
                                     {**{f"ProcessDown process={p}": 60 for p in PROCESSES}, "ServiceAway service=platform-api": 60,
                                      **{f"FiguresMissing figures={f}": 120 for f in ("of the journal", "of the processes", "of the API", "of the copies")}}),
    "nobody can read the controller": ('^(leader|controller).*job="controller"', {**those('^(leader|controller).*job="controller"'), **{up("controller", pod=p): broken(0, 1) for p in ("c1", "c2")}},
                                       {"ControllerDown": 60, "FiguresMissing figures=of the controller": 120}),
    "the probes have ended": ("^probe_success", {**those("^probe_success"), **{up("services", service=s): broken(0, 1) for s in SERVICES}, up("monitoring", part="probes"): broken(0, 1)},
                              {"FiguresMissing figures=of the probes": 120, "MonitoringPartDown part=probes": 120}),
}


def values(function):
    """promtool's notation. Equal values one after the other become one word."""
    words, last, times = [], object(), 0
    for t in [*range(0, END + 1, STEP), None]:
        value = "end" if t is None else function(t)
        if value == last:
            times += 1
            continue
        if last is None:
            words.append("stale" + (f" _x{times}" if times else ""))
        elif words or times or t:
            words.append(f"{last}x{times}" if times else str(last))
        last, times = value, 0
    return " ".join(words)


def firing(names):
    """The samples that promtool has to find: one for every alert that fires."""
    out = []
    for name in names:
        alert, _, rest = name.partition(" ")
        labels = dict(re.findall(r"(\w+)=(.*?)(?= \w+=|$)", rest))
        out.append({"labels": "{" + ", ".join(f'{k}="{v}"' for k, v in {"alertname": alert, **labels}.items()) + "}", "value": 1})
    return out


def scene(name, changes, alerts, quiet=()):
    """One test of promtool: nothing before, each alert exactly when it has to come, and nothing a while after the repair.
    quiet has more moments at which nothing may fire."""
    figures = {**HEALTHY, **changes}
    expected = {BREAKS - STEP: [], **{t: [] for t in quiet}}
    for t in sorted({BREAKS + after for after in alerts.values()}):
        for moment in (t - STEP, t):
            expected[moment] = [a for a, after in alerts.items() if moment >= BREAKS + after]
    expected[HEALS - STEP] = list(alerts)
    expected[END] = []
    if min(alerts.values(), default=STEP) == 0:
        expected[BREAKS - STEP] = []
    return {"name": name, "interval": f"{STEP}s", "input_series": [{"series": s, "values": values(f)} for s, f in figures.items()],
            "promql_expr_test": [{"expr": f'count by ({", ".join(LABELS)}) (ALERTS{{alertstate="firing", alertname!="Watchdog"}})', "eval_time": f"{t}s", "exp_samples": firing(names)}
                                 for t, names in sorted(expected.items())]}


def promtool(tests, name):
    """Runs these tests. Whatever does not fit is in the error."""
    image, digest = lib.lock()["image", "prom/prometheus"]
    with tempfile.TemporaryDirectory() as folder:
        file = pathlib.Path(folder, "test.yml")
        file.write_text(json.dumps({"rule_files": ["/rules/rules.yml"], "evaluation_interval": f"{STEP}s", "tests": tests}))
        pathlib.Path(folder).chmod(0o755)
        out = run("docker", "run", "--rm", "--network", "none", "--memory", "512m", "-v", f"{MONITORING}:/rules:ro", "-v", f"{folder}:/tests:ro",
                  "--entrypoint", "promtool", f"prom/prometheus:{image}@{digest}", "test", "rules", "/tests/test.yml", ok=False)
    with open(evidence("promtool.txt"), "a") as log:
        log.write(f"# {name}\n{out.stdout}{out.stderr}\n")
    assert out.returncode == 0, (out.stdout + out.stderr)[:3000]


@check("no alert uses the health Ready alone")
def _():
    for name, rule in RULES.items():
        assert not re.search(r'status(=|!=|=~|!~)"[^"]*Ready', rule["expr"]), name


@check("nothing fires on a platform where a lot is going on and nothing is wrong")
def _():
    promtool([scene("healthy", {}, {}), scene("the forge stands still for its daily copy", COPIED, {}, range(BREAKS, BREAKS + COPY + 60, STEP))], "healthy")


@check("every alert fires at its time, for the right thing, and ends after the repair")
def _():
    tested = {a.split()[0] for _, alerts in CASES.values() for a in alerts}
    assert tested == set(RULES) - {"FiguresMissing", "Watchdog"} | {"FiguresMissing"}, set(RULES) ^ tested
    middle = ("the backup process ends while the forge stands still for its copy",
              {**silent("backup"), copy("backup_stands_still", service="forge"): lambda t: None if BREAKS <= t < HEALS else int(BREAKS - 60 <= t < BREAKS), probe("forge"): broken(0, 1)},
              {"ProcessDown process=backup": 60, "ServiceAway service=forge": 60, "FiguresMissing figures=of the copies": 120})
    promtool([*(scene(name, *case) for name, case in CASES.items()), scene(*middle)], "cases")
    return f"{len(CASES) + 1} faults"


@check("no source of figures can fall silent without a critical alert")
def _():
    for name, (_, _, alerts) in SOURCES.items():
        assert any(RULES[a.split()[0]]["labels"]["severity"] == "critical" for a in alerts), name
    promtool([scene(name, *case) for name, (_, *case) in SOURCES.items()], "sources")
    return f"{len(SOURCES)} sources"


@check("for every alert it is known what fires when its figures are missing, and the runbook says the same")
def _():
    runbook = (ROOT / "docs" / "runbooks" / "alerts.md").read_text()
    # A process or a service that does not answer has the figure 0. That one is never missing.
    lines, delay = [], {}
    for fault, (changes, alerts) in CASES.items():
        for alert, seconds in alerts.items():
            name = alert.split()[0]
            delay[name] = max(delay.get(name, 0), seconds)
            read = [s for s in changes if not s.startswith("up{") and s.split("{")[0] in RULES[name]["expr"]] if name != "FiguresMissing" else []
            for source, (pattern, _, instead) in SOURCES.items():
                if any(re.search(pattern, s) for s in read):
                    lines.append((name, source, ", ".join(sorted({a.split()[0] for a in instead}))))
            if not read:
                lines.append((name, "", name))
    for name in set(RULES) - {"Watchdog"}:
        instead = [other for alert, _, other in lines if alert == name]
        told = re.search(rf"^### {name}\n.*?^\*\*Without figures\.\*\* (.*?)$", runbook, re.S | re.M)[1]
        # The first source is the usual one. The end of the whole platform is only the sum of the others.
        for other in {a for alert, source, others in lines if alert == name and source != "the whole platform has ended" for a in others.split(", ")}:
            assert other in told, f"the runbook does not say that {other} fires when the figures of {name} are missing"
        assert instead, f"nobody knows what {name} does without its figures"
        for other in instead:
            assert any(RULES[a]["labels"]["severity"] == "critical" for a in other.split(", ")) or RULES[name]["labels"]["severity"] != "critical", (name, other)
    evidence("without-figures.tsv").write_text("alert\twhat is silent\twhat fires instead\n" + "".join("\t".join(line) + "\n" for line in dict.fromkeys(lines)))
    evidence("delays.tsv").write_text("alert\tseverity\tfires after seconds\n" + "".join(f"{n}\t{RULES[n]['labels']['severity']}\t{s}\n" for n, s in delay.items()))


@check("every alert says what is affected, who acts, why it happens, what to do first, and where to read on")
def _():
    runbook = (ROOT / "docs" / "runbooks" / "alerts.md").read_text()
    for name, rule in RULES.items():
        labels, notes = rule["labels"], rule["annotations"]
        assert labels["severity"] in ("critical", "warning") or name == "Watchdog", name
        assert labels["owner"] in ("platform-operator", "tenant-maintainer") and labels["surface"], name
        assert all(notes[k].strip() for k in ("summary", "impact", "cause", "action")), name
        assert notes["runbook"] == f"docs/runbooks/alerts.md#{name.lower()}", name
        section = re.search(rf"^### {name}\n(.*?)(?=^##|\Z)", runbook, re.S | re.M)
        parts = ["**Look", "epair", "**Over** when", "**Without figures.**"] if name != "Watchdog" else ["**Without figures.**"]
        assert section and all(p in section[1] for p in parts), f"the runbook has no complete section for {name}"
    critical = [n for n, r in RULES.items() if r["labels"]["severity"] == "critical"]
    return f"{len(critical)} critical, {len(RULES) - len(critical) - 1} warnings and the watchdog"


if __name__ == "__main__":
    lib.main()
