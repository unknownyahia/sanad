"""What the M4 checks share: a monitoring for the platform of a test, and somebody who hears its alerts."""
import gzip
import http.server
import json
import os
import pathlib
import secrets
import sys
import threading
import time
import urllib.parse
import urllib.request

TESTS = pathlib.Path(__file__).resolve().parents[1]
sys.path[1:1] = [str(TESTS / "m3")]

from common import Requests, lab, m1, revoke            # noqa: E402  it makes the helpers of M0 to M3 importable
from lib import ROOT, evidence, run, until              # noqa: E402

PORTS = {"PROMETHEUS": 19090, "ALERTMANAGER": 19093, "PROBES": 19115, "GRAFANA": 13001}      # beside the lab's own
FIGURES, RECEIVER = 19181, 19099                        # the first of the platform's six ports, and who hears the alerts
SUBJECT = ("process", "service", "loop", "tenant", "state", "figures", "part", "place", "copy")


def named(labels):
    """An alert as one word for each thing that it is about, such as "WorkFails process=git-worker loop=jobs"."""
    return " ".join([labels["alertname"], *(f"{k}={labels[k]}" for k in SUBJECT if labels.get(k))])


class Monitoring:
    """The real rules and the real configuration, with other addresses. history holds what happened
    to every alert: (time, alert, "fires", "ends", "told" or "told the end")."""
    PROJECT = "sanad-alerts-test"

    def __init__(self, platform, database):
        self.work, self.secrets = platform.data / "monitoring", platform.data / "monitoring-secrets"
        self.history, self.firing, self.database = [], set(), database
        (self.secrets / "alertmanager").mkdir(parents=True, mode=0o700)
        (self.secrets / "alertmanager" / "receiver").write_text(f"http://127.0.0.1:{RECEIVER}/")

    def start(self):
        told, history = {"firing": "told", "resolved": "told the end"}, self.history

        class Receiver(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                for alert in json.loads(self.rfile.read(int(self.headers["Content-Length"])))["alerts"]:
                    history.append((time.monotonic(), named(alert["labels"]), told[alert["status"]]))
                self.send_response(200)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def log_message(self, *_):
                pass
        threading.Thread(target=http.server.ThreadingHTTPServer(("127.0.0.1", RECEIVER), Receiver).serve_forever, daemon=True).start()
        lab.atexit.register(self.stop)
        moved = {8081: lab.API.split(":")[1], 5432: self.database.split(":")[1], 9090: 19090, 9093: 19093, 9115: 19115, 3001: 13001, **{9181 + n: FIGURES + n for n in range(6)}}
        run("bash", "scripts/monitoring.sh", MONITORING=self.PROJECT, WORK=str(self.work), SECRETS=str(self.secrets), **{k: str(v) for k, v in PORTS.items()},
            ADDRESSES=";".join(f"s/127\\.0\\.0\\.1:{old}/127.0.0.1:{new}/" for old, new in moved.items()))
        self.since = time.monotonic()
        threading.Thread(target=self.watch, daemon=True).start()

    def stop(self):
        run("docker", "compose", "-p", self.PROJECT, "-f", "deploy/monitoring/compose.yaml", "down", ok=False)

    def containers(self):
        return run("docker", "compose", "-p", self.PROJECT, "-f", "deploy/monitoring/compose.yaml", "ps", "-aq").split()

    def ask(self, path, **query):
        """What Prometheus answers."""
        with urllib.request.urlopen(f"http://127.0.0.1:{PORTS['PROMETHEUS']}/api/v1/{path}?{urllib.parse.urlencode(query)}", timeout=10) as answer:
            return json.load(answer)["data"]

    def values(self, query):
        """The answer to a query for this moment, as [(labels, value)]."""
        return [(r["metric"], float(r["value"][1])) for r in self.ask("query", query=query)["result"]]

    def watch(self):
        while True:
            try:
                now = {named(a["labels"]) for a in self.ask("alerts")["alerts"] if a["state"] == "firing"}
            except (OSError, ValueError):
                now = self.firing                       # it did not answer, so nothing is known to have changed
            t = time.monotonic()
            self.history += [(t, a, "fires") for a in sorted(now - self.firing)] + [(t, a, "ends") for a in sorted(self.firing - now)]
            self.firing = now
            time.sleep(1)

    def after(self, alert, what, since):
        """How many seconds after this moment it happened first, or None."""
        return next((t - since for t, name, happened in list(self.history) if (name, happened) == (alert, what) and t >= since), None)

    def save(self):
        with open(evidence("alerts.tsv"), "w") as out:
            out.write("seconds\talert\twhat\n" + "".join(f"{t - self.since:.0f}\t{a}\t{w}\n" for t, a, w in list(self.history)))


def backups(platform):
    """The backup process for a test that is about something else, with a stand-in for Docker.
    m4_05_backups.py has the real one."""
    lab.build("backup")
    docker, wal = platform.data / "docker", platform.data / "wal"
    for folder in (docker, wal, platform.data / "store"):
        folder.mkdir(parents=True, exist_ok=True)
    for name, content in (("system", "1"), ("start", "0/1000028 on timeline 1"), ("running", "")):
        (docker / name).write_text(content)
    (wal / f"{'0' * 7}1{'0' * 15}1.gz").write_bytes(gzip.compress(bytes(24) + (1).to_bytes(8, "little") + bytes(32)))
    process = lab.Process("backup", store=platform.data / "store" / "backups", log=wal, data=platform.data / "backup", metrics=f"127.0.0.1:{FIGURES + 4}")
    process.env = {"DOCKER_STATE": str(docker), "PATH": f"{ROOT}/internal/backup/testdata/bin:{os.environ['PATH']}"}
    return process.start()


def portal(platform):
    """The portal for a test in which nobody uses it. So its password at Keycloak is only a word.
    m4_03_portal.py has people who sign in."""
    lab.build("portal")
    (platform.data / "portal").write_text(secrets.token_urlsafe(32))
    return lab.Process("portal", listen="127.0.0.1:0", api=f"http://{lab.API}", client_secret_file=platform.data / "portal", metrics=f"127.0.0.1:{FIGURES + 5}").start()


class Fault:
    """Something that is broken, the alerts that somebody has to hear of, and in quiet the ones that
    fire and are held back, because another alert says the same. The table delays.tsv says how long
    everything took."""
    ROWS = []

    def __init__(self, monitoring, what, *alerts, quiet=(), repair=lambda: None):
        self.monitoring, self.what, self.alerts, self.quiet, self.repair, self.since, self.took = monitoring, what, alerts, quiet, repair, time.monotonic(), {}

    def fires(self, within):
        """Waits until all its alerts have fired, and until the receiver knows them. within counts from the fault."""
        happened = lambda alert, what: self.monitoring.after(alert, what, self.since)
        for alert in (*self.alerts, *self.quiet):
            left = lambda extra=0: max(within + extra - (time.monotonic() - self.since), 5)
            until(lambda: happened(alert, "fires") is not None, f"{alert} to fire", left(), 0.5)
            assert happened(alert, "fires") <= within, f"{alert} took {happened(alert, 'fires'):.0f} s"
            if alert in self.alerts:
                until(lambda: happened(alert, "told") is not None, f"somebody to hear of {alert}", left(60), 0.5)
        if self.quiet:
            time.sleep(25)                              # Alertmanager waits for 15 seconds before it tells anybody
        heard = [alert for alert in self.quiet if happened(alert, "told") is not None]
        assert not heard, f"one fault set off several calls: {heard}"
        self.took = {alert: (happened(alert, "fires"), happened(alert, "told")) for alert in (*self.alerts, *self.quiet)}
        return ", ".join(f"{alert.split()[0]} after {fired:.0f} s" for alert, (fired, _) in self.took.items())

    def ends(self, within=300):
        """Repairs it, and waits until no alert of it is left."""
        self.repair()
        repaired = time.monotonic()
        for alert in (*self.alerts, *self.quiet):
            until(lambda: alert not in self.monitoring.firing, f"{alert} to end", max(within - (time.monotonic() - repaired), 5), 0.5)
            ended = self.monitoring.after(alert, "ends", repaired)
            Fault.ROWS.append((self.what, alert, *(f"{s:.0f}" if s is not None else "-" for s in (*self.took[alert], ended if ended is not None else 0))))
        with open(evidence("delays.tsv"), "w") as out:
            out.write("fault\talert\tfires after s\tsomebody is told after s\tends s after the repair\n" + "".join("\t".join(row) + "\n" for row in Fault.ROWS))
        return f"over {time.monotonic() - repaired:.0f} s after the repair"


__all__ = ["Fault", "Monitoring", "Requests", "backups", "lab", "m1", "portal", "revoke"]
