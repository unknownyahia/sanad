#!/usr/bin/env python3
"""Package 4.1: every critical alert fires when its fault really happens, somebody hears of it, and it ends after the repair.

    tests/m4/m4_01_alerts.py         # about 40 minutes

Needs the lab with metrics-server, its services and `make controller`. The checks run a platform
and a monitoring of their own beside the lab's, with the real rules. m4_01_rules.py checks the
same rules on invented figures, at every moment and with every source of figures missing.

Let nothing else use the lab meanwhile. The checks stop the controller, metrics-server and the
registry for some minutes, and a transaction that they leave open hides new events from the audit
trail of every journal on the server.
"""
import json
import re
import socket
import sys
import time

from monitoring import FIGURES, PORTS, Fault, Monitoring, backups, lab, portal, revoke
import cut as cuts
import forge
import psycopg
from images import Image
from lab import cut_everywhere
from lib import ROOT, check, evidence, kubectl, main, run, until

sys.path.append(str(ROOT / "deploy" / "monitoring"))
import dashboards                                       # noqa: E402

faults = {}


def fault(name, *alerts, **more):
    faults[name] = Fault(watch, name, *alerts, **more)
    return faults[name]


def scale(what, namespace, replicas):
    kubectl("scale", what, "-n", namespace, f"--replicas={replicas}")


def cut_off(line, name):
    """The server does not answer any more, on the connections that are open as well."""
    line.away.add(name)
    with line.lock:
        line.life += 1


def auto(image):
    spec = lab.wanted(image)
    spec["scaling"] = {"mode": "auto", "minReplicas": 2, "maxReplicas": 3, "targetCPUUtilization": 80}
    return spec


@check("nothing fires while a platform with apps works, and the watchdog is heard")
def _():
    global platform, watch, copies, alpha, beta, gamma, line, wire
    platform = lab.Platform("m4_01")
    alpha, beta, gamma = (platform.tenant(f"al-{n}") for n in ("alpha", "beta", "gamma"))
    line = cut_everywhere(platform.journal)                                     # in front of all servers of the merge service
    wire = cuts.Cut(database=("127.0.0.1", 5432))                               # in front of the journal, for everybody
    store = f"git://{line.address('store')}"
    platform.start(database=wire.address("database"), figures=FIGURES, forge=f"http://{line.address('forge')}", kubernetes=f"http://{line.address('cluster')}", kubernetes_ca="",
                   ledger=f"{store}/ledger.git", mirrors=f"{store}/mirrors")
    copies = backups(platform)
    portal(platform)
    watch = Monitoring(platform, wire.address("database"))
    watch.start()
    apps = [(alpha, alpha.create("web", Image("web", like="a"))), (gamma, gamma.create("still", Image("still", like="a"))),
            (beta, beta.accepted(beta.path(), {"name": "auto", "spec": auto(Image("auto", like="a"))}))]
    for tenant, operation in apps:
        tenant.approve(operation)
    for tenant, operation in apps:
        tenant.reach(operation, "Ready")
    assert lab.Person("lina").call("GET", alpha.path())[0] == 404               # a refusal, which a panel shows as well
    working = time.monotonic()
    until(lambda: json.loads(beta.kubectl("get", "hpa", "auto", "-o", "json"))["status"].get("currentMetrics"), "the autoscaler to know the load", 120)
    until(lambda: watch.after("Watchdog", "told", 0) is not None, "somebody to hear the watchdog", 60)
    time.sleep(max(0, 150 - (time.monotonic() - working)))                      # long enough for everything that would be wrong from the start
    early = [a for _, a, what in watch.history if what == "fires" and a != "Watchdog"]
    assert not early, early


@check("both dashboards are there, and every question of theirs gets an answer")
def _():
    password = (watch.secrets / "grafana" / "admin").read_text().strip()

    def grafana(path):
        return json.loads(run("curl", "-sSf", "-K", "-", f"http://127.0.0.1:{PORTS['GRAFANA']}{path}", stdin=f'user = "admin:{password}"'))
    found = {d["uid"] for d in grafana("/api/search?tag=sanad")}
    assert found == set(dashboards.DASHBOARDS), found
    assert grafana("/api/datasources/uid/prometheus/health")["status"] == "OK"
    asked, silent = 0, []
    for uid in found:
        shown = grafana(f"/api/dashboards/uid/{uid}")
        assert shown["meta"]["provisioned"] and len(shown["dashboard"]["panels"]) == len(dashboards.DASHBOARDS[uid][3]), uid
        for panel in shown["dashboard"]["panels"]:
            about, defaults = panel["description"], panel["fieldConfig"]["defaults"]
            assert "\n\nEmpty: " in about and defaults["unit"] and defaults["noValue"], f"{panel['title']} does not say how to read it"
            for target in panel["targets"]:
                asked += 1
                if not watch.values(target["expr"].replace("$__rate_interval", "1m")):
                    silent.append(f"{panel['title']}: {target['legendFormat']}")
    # Nothing is wrong now, so the two lists of alerts are empty, and only one write mode is in force.
    assert set(silent) == {"What fires: ", "What has fired: {{alertname}}", "New work: restricted", "New work: recovery"}, silent
    return f"{asked} questions"


@check("no figure names an app, a person, an operation, a commit or an address")
def _():
    values, series = set(), 0
    for labels, _ in watch.values('{job=~"platform|controller"}'):
        series += 1
        values |= {v for k, v in labels.items() if k not in ("instance", "le", "pod")}
    names = {"web", "still", "auto", *platform.people, *(str(i) for i in platform.people.values())}
    assert not values & names, values & names
    odd = [v for v in values if re.search(r"[0-9a-f]{8}-[0-9a-f]{4}-|[0-9a-f]{40}|https?://|@", v)]
    assert not odd, odd
    return f"{series} series with {len(values)} different words"


@check("nothing of the monitoring and of the platform's figures is open to the network")
def _():
    outside = run("hostname", "-I").split()[0]
    for port in (*PORTS.values(), *range(FIGURES, FIGURES + 6)):
        socket.create_connection(("127.0.0.1", port), 5).close()
        try:
            socket.create_connection((outside, port), 5).close()
        except ConnectionRefusedError:
            continue
        raise AssertionError(f"port {port} is open to the network")
    listening = {a.rsplit(":", 1)[0] for a in re.findall(r"LISTEN\s+\d+\s+\d+\s+(\S+)", run("ss", "-ltn")) if int(a.rsplit(":", 1)[1]) in PORTS.values()}
    assert listening == {"127.0.0.1"}, listening
    assert not re.search(r":9094\b", run("ss", "-lntu")), "Alertmanager looks for others of its kind"


# --- eleven things that break at the same time, each in its own place -------------------
def forget_a_transaction(*settings):
    """In another database of the same server, as somebody with nothing to do with the platform."""
    session = psycopg.connect(platform.journal.address("postgres"))
    for setting in settings:
        session.execute(setting)
    session.commit()
    session.execute("CREATE TEMPORARY TABLE forgotten (n int)")
    return session


def seen(operation):
    return platform.operator("SELECT count(*) FROM platform.audit_trail WHERE operation_id = %s", operation)[0][0]


@check("a forgotten transaction hides the audit trail from everybody, and the server ends it after a minute")
def _():
    limit = platform.operator("SELECT setting FROM pg_settings WHERE name = 'idle_in_transaction_session_timeout'")[0][0]
    assert limit == "60000", f"the database server has another limit: {limit}"
    session, began = forget_a_transaction(), time.monotonic()
    operation = alpha.create("hidden", Image("hidden", like="a"))
    alpha.reach(operation, "AwaitingApproval")
    events = platform.operator("SELECT count(*) FROM platform.operation_events WHERE operation_id = %s", operation)[0][0]
    assert events >= 3 and seen(operation) == 0, (events, seen(operation))
    until(lambda: seen(operation) >= 3, "the events to appear", 80, 0.5)
    took = time.monotonic() - began
    try:
        session.execute("SELECT 1")
    except psycopg.Error as exc:
        assert "idle-in-transaction timeout" in str(exc), exc
    else:
        raise AssertionError("the session is still there")
    assert 55 < took < 75, took
    assert "AuditTrailHeld" not in watch.firing
    return f"{events} events were hidden for {took:.0f} s"


@check("eleven things break at the same time")
def _():
    # The backup process starts again and finds no copy of the forge, so it makes one. The Docker of
    # this test hangs when the forge has to be started again.
    copies.stop()
    for old in (platform.data / "store" / "backups").glob("forge.*"):
        old.unlink()
    (platform.data / "docker" / "hold-start").touch()
    copies.start()
    until(lambda: watch.values('sanad_backup_stands_still == 1'), "the standstill to be announced", 60)
    fault("Docker hangs while it starts the forge after its copy", "StandstillTooLong service=forge", repair=(platform.data / "docker" / "hold-start").unlink)

    scale("deployment/application-controller", "platform-system", 1)
    lab.atexit.register(scale, "deployment/application-controller", "platform-system", 2)
    fault("one replica of the controller stops", "ControllerWithoutReserve", repair=lambda: scale("deployment/application-controller", "platform-system", 2))

    # What has to be merged and recorded before the recovery store is away.
    global slow
    slow = alpha.create("slow", Image("slow", like="a"), FIXTURE_READY="false")
    late = alpha.create("late", Image("late", like="a"))
    alpha.approve(slow)
    alpha.reach(slow, "Progressing")
    fault("a release never becomes ready", "ReleaseUnfinished", repair=lambda: lab.Person("mona").call("POST", f"/v1/operations/{slow}/close", {"comment": "It never becomes ready"}))
    old = json.loads(alpha.kubectl("get", "applications.sanad.internal", "web", "-o", "json"))["spec"]["image"]
    revoke(platform, type("Revoked", (), {"reference": old}), "a fault was found in it")

    # The forge has merged, and the store is gone before the merge is recorded.
    platform.merge_service.stop()
    line.start(platform.merge_service, ("from the forge: the answer to POST /pulls/N/merge", 1), "freeze")
    alpha.approve(late)
    until(line.acted.is_set, "the merge", 60, 0.01)
    line.away.add("store")
    line.release()
    fault("the recovery store is away", "OperationStuck state=Approved", "RecordsNotCompared process=merge-service loop=images", f"RecordsNotCompared process=merge-service loop=lifecycles tenant={alpha.name}",
          repair=line.away.clear)

    def fix_apps():
        # The release that never became ready has left its app in the same state, so both get a fix.
        for name in ("web", "slow"):
            change = alpha.change(name, Image(f"{name}-2", like="a"))
            alpha.approve(change)
            alpha.reach(change, "Ready")
    alpha.kubectl("delete", "pod", alpha.pods("web")[0]["metadata"]["name"], "--wait=false")
    fault("a revoked image loses a Pod", f"AppDegraded tenant={alpha.name}", repair=fix_apps)

    platform.git_worker.stop()
    alpha.create("waits", Image("waits", like="a"))
    fault("the Git worker has ended", "ProcessDown process=git-worker", quiet=["OperationStuck state=Accepted"], repair=platform.git_worker.start)

    protection = f"/repos/{beta.forge.repo}/branch_protections"
    forge.must(forge.api(forge.OPERATOR, "DELETE", protection + "/%7Bmain%7D"))
    recorded = beta.forge.fetch()
    stranger = beta.forge.new_commit("stranger", parent=recorded)
    beta.forge.push(forge.OPERATOR, f"{stranger}:refs/heads/main")

    def put_main_back():
        back = beta.forge.local.commit(beta.forge.local.git("rev-parse", recorded + "^{tree}"), [stranger], "Put main back\n", forge.OPERATOR, int(time.time()))
        beta.forge.push(forge.OPERATOR, f"{back}:refs/heads/main")
        forge.must(forge.api(forge.OPERATOR, "POST", protection, forge.rule(["mona", "rita"])))
    fault("somebody changes main", f"MainChangedOutside tenant={beta.name}", repair=put_main_back)

    scale("deployment/metrics-server", "kube-system", 0)
    lab.atexit.register(scale, "deployment/metrics-server", "kube-system", 1)
    fault("metrics-server is away", f"AutoscalerBlind tenant={beta.name}", repair=lambda: scale("deployment/metrics-server", "kube-system", 1))

    gamma.pause()
    fault("Argo CD stands still", f"StatusUnknown tenant={gamma.name}", repair=lambda: gamma.pause(False))

    right = json.loads(gamma.kubectl("get", "rolebinding", "application-controller", "-o", "json"))
    right["metadata"] = {k: right["metadata"][k] for k in ("name", "namespace")}
    gamma.kubectl("delete", "rolebinding", "application-controller")
    gamma.kubectl("delete", "service", "still")
    fault("the controller lacks a right", "ReconcileErrors", repair=lambda: kubectl("apply", "-f", "-", stdin=json.dumps(right)))

    session = forget_a_transaction("SET idle_in_transaction_session_timeout = 0")
    fault("a transaction without a limit is forgotten", "AuditTrailHeld", repair=session.close)


# name of the fault, and how long it may take until its alerts fire
for name, within in (("somebody changes main", 60), ("a transaction without a limit is forgotten", 170), ("Argo CD stands still", 240), ("metrics-server is away", 330)):
    @check(f"{name}: the alert fires, and ends after the repair")
    def _(name=name, within=within):
        return f"{faults[name].fires(within)}, {faults[name].ends()}"


@check("the Git worker has ended: somebody is told once, although a request gets no proposal as well")
def _():
    return f"{faults['the Git worker has ended'].fires(380)}, {faults['the Git worker has ended'].ends()}"


@check("the controller lacks a right: the alert fires, and ends after the repair")
def _():
    said = f"{faults['the controller lacks a right'].fires(420)}, {faults['the controller lacks a right'].ends()}"
    until(lambda: gamma.kubectl("get", "service", "still", "--ignore-not-found"), "the Service to be there again", 60)
    return said


@check("a revoked image loses a Pod: the maintainers are told")
def _():
    return faults["a revoked image loses a Pod"].fires(300)


@check("a release never becomes ready: a warning comes, and a maintainer ends the release")
def _():
    said = faults["a release never becomes ready"].fires(660)
    faults["a release never becomes ready"].repair()
    alpha.reach(slow, "Degraded")
    return said


@check("one replica of the controller stops: a warning comes, and ends after the repair")
def _():
    name = "one replica of the controller stops"
    return f"{faults[name].fires(700)}, {faults[name].ends()}"


@check("Docker hangs while it starts the forge after its copy: the announced time is over, and somebody is told")
def _():
    name = "Docker hangs while it starts the forge after its copy"
    return f"{faults[name].fires(780)}, {faults[name].ends()}"


@check("the recovery store is away: somebody is told of the merge without a record, and of the lists that nobody compares")
def _():
    return f"{faults['the recovery store is away'].fires(1300)}, {faults['the recovery store is away'].ends()}"


@check("a new release ends the trouble of both apps, and no release is unfinished any more")
def _():
    # The merge without a record was an unfinished release as well, so that warning could not end earlier.
    return f"{faults['a revoked image loses a Pod'].ends()}, {faults['a release never becomes ready'].ends()}"


@check("the controller and the observer have ended: their alerts fire, and that figures are missing")
def _():
    scale("deployment/application-controller", "platform-system", 0)
    first = fault("the controller has ended", "ControllerDown", quiet=["FiguresMissing figures=of the controller"], repair=lambda: scale("deployment/application-controller", "platform-system", 2))
    platform.observer.stop()
    second = fault("the observer has ended", "ProcessDown process=status-observer", quiet=["FiguresMissing figures=of the journal"], repair=platform.observer.start)
    return ", ".join([first.fires(200), second.fires(200), second.ends(), first.ends()])


@check("the merge service dies in the middle of a merge, the registry ends, and an operator stops all writes")
def _():
    operation = alpha.create("torn", Image("torn", like="a"))
    alpha.reach(operation, "AwaitingApproval")
    platform.merge_service.stop()
    line.start(platform.merge_service, ("to the forge: POST /pulls/N/merge", 1), "kill")
    alpha.approve(operation)
    until(line.acted.is_set, "the merge call", 60, 0.01)
    line.disarm()
    merge = fault("the merge service dies in a merge", "ProcessDown process=merge-service", "MergeUnresolved state=Merging", repair=lambda: line.start(platform.merge_service))
    run("docker", "stop", "sanad-registry")
    lab.atexit.register(run, "docker", "start", "sanad-registry")
    registry = fault("the registry has ended", "ServiceAway service=registry", repair=lambda: run("docker", "start", "sanad-registry"))
    platform.operator("UPDATE platform.platform_state SET write_mode = 'restricted', mode_reason = 'a test stops all writes'")
    writes = fault("an operator stops all writes", "WritesStopped", repair=lambda: platform.operator("UPDATE platform.platform_state SET write_mode = 'open', mode_reason = NULL"))
    given = platform.operator("SELECT platform.give_emergency_access(t.id, m.principal_id, 'a test', '1 second') FROM platform.tenants t JOIN platform.memberships m ON m.tenant_id = t.id WHERE t.name = %s AND m.role = 'developer'", beta.name)
    assert given == [("given",)], given
    access = fault("an emergency access outlives its time", f"EmergencyAccessOverdue tenant={beta.name}", repair=lambda: platform.operator("SELECT platform.end_emergency_access(id) FROM platform.tenants WHERE name = %s", beta.name))
    said = [registry.fires(100), registry.ends(), access.fires(120), access.ends(), writes.fires(100), merge.fires(380), merge.ends(), writes.ends()]
    alpha.reach(operation, "Ready")
    return ", ".join(said)


@check("the journal's database is away: everything complains, and somebody hears only that the database is away")
def _():
    wire.shut("database")
    away = fault("the journal's database is away", "ServiceAway service=database", quiet=["ServiceAway service=platform-api", "ApiFailing", "FiguresMissing figures=of the journal",
                 "WorkFails process=git-worker loop=jobs", "WorkFails process=merge-service loop=tenants", "WorkFails process=status-observer loop=tenants"], repair=lambda: wire.reopen("database"))
    person = lab.Person("dana")
    person.token()
    codes = set()
    until(lambda: codes.add(person.call("GET", "/v1/tenants")[0]) or "WorkFails process=status-observer loop=tenants" in watch.firing, "the work to fail", 280, 1)
    assert codes == {503}, codes
    return f"{away.fires(280)}, {away.ends()}"


@check("the database takes connections and gives no answer: somebody hears that the API cannot work")
def _():
    # The probe of the database only sees a connection. The API is ready only while it can read the journal.
    cut_off(wire, "database")
    silent = fault("the journal's database gives no answer", "ServiceAway service=platform-api", repair=wire.away.clear)
    return f"{silent.fires(100)}, {silent.ends()}"


@check("after all repairs nothing fires, everybody was told that it is over, and the monitoring stayed within its limits")
def _():
    until(lambda: not watch.firing - {"Watchdog"}, "every alert to end", 400)

    def unaware():
        """The alerts of which the receiver heard last that they fire."""
        heard = {name: what for _, name, what in list(watch.history) if what.startswith("told") and name != "Watchdog"}
        return [name for name, what in heard.items() if what == "told"]
    until(lambda: not unaware(), "somebody to hear of every end", 300)
    states = dict(platform.operator("SELECT state, count(*) FROM platform.operations WHERE closed_at IS NULL GROUP BY state"))
    assert set(states) <= {"AwaitingApproval"}, states
    used = [json.loads(text) for text in run("docker", "stats", "--no-stream", "--format", "json", *watch.containers()).splitlines()]
    evidence("containers.json").write_text(json.dumps(used, indent=1))
    killed = [i for i in watch.containers() if json.loads(run("docker", "inspect", i))[0]["State"]["OOMKilled"]]
    assert not killed, killed
    watch.save()
    alerts = {a.split()[0] for _, a, what in watch.history if what == "fires"}
    return f"{len(alerts) - 1} different alerts. " + ", ".join(f"{u['Name'].split('-')[-2]} {u['MemUsage'].split(' /')[0]}" for u in used)


if __name__ == "__main__":
    main()
