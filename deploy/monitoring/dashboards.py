#!/usr/bin/env python3
"""The dashboards of the platform. scripts/monitoring.sh calls this and Grafana reads the result:

    python3 deploy/monitoring/dashboards.py FOLDER

Each panel says in its description what it shows, how to read its labels, and what it means when
it is empty. An empty panel says that in place of its value, because a figure that is missing must
never look like a good one. For the same reason the tiles ask for the value of this moment only.
"""
import json
import pathlib
import sys

# One set of colors for the light and the dark background. They stay apart for people who do not
# see all colors, in this order. The last three are for states, and a word is always beside them.
BLUE, ORANGE, AQUA, YELLOW, PINK, VIOLET = "#338ced", "#e76624", "#00a888", "#d28e05", "#e24d8b", "#856fe9"
GOOD, WARNING, CRITICAL, GRAY = "#0aac23", "#fbb315", "#dc3c3d", "#8c8c8c"
SERIES = (BLUE, ORANGE, AQUA, YELLOW, PINK, VIOLET)  # a seventh line in one picture would need a color that was checked beside these

FAILED = 'outcome=~"internal_error|dependency_unavailable"'
OPEN = ("Accepted", "PreparingChange", "AwaitingApproval", "Merging", "ReconciliationRequired", "Approved", "Syncing", "Progressing", "Blocked", "ObservationUnknown")
NO_JOURNAL = "Nobody can read the journal"
ZERO = "0 * max(sanad_write_mode)"  # a zero that is there only while the journal can be read
NO_POD = '0 * max(up{job="monitoring"})'  # and one for the controller, which has no figure at all when it has no Pod


def rate(metric, by="", window="$__rate_interval"):
    """How often something happens in a minute."""
    return f"60 * sum {by} (rate({metric}[{window}]))".replace("  ", " ")


def within(metric, share=0.95):
    """The time within which this share of the calls has ended."""
    return f"histogram_quantile({share}, sum by (le) (rate({metric}[5m])))"


def panel(kind, title, what, unit, empty, queries, options, custom=None, now=False, table=False, **defaults):
    targets = [{"refId": chr(65 + i), "expr": expr, "legendFormat": name, "instant": now, "range": not now, "format": "table" if table else "time_series"}
               for i, (name, expr, _) in enumerate(queries)]
    colors = [{"matcher": {"id": "byName", "options": name}, "properties": [{"id": "color", "value": {"mode": "fixed", "fixedColor": color}}] + LIMIT * (color == "text")}
              for name, _, color in queries if color]
    return {"type": kind, "title": title, "description": f"{what}\n\nEmpty: {empty}.", "datasource": {"type": "prometheus", "uid": "prometheus"}, "targets": targets, "options": options,
            "fieldConfig": {"defaults": {"unit": unit, "noValue": empty, "custom": custom or {}, **defaults}, "overrides": colors}}


# A limit is a thin broken line, and the legend gives its name and its number.
LIMIT = [{"id": "custom.lineStyle", "value": {"fill": "dash", "dash": [6, 4]}}, {"id": "custom.lineWidth", "value": 1}, {"id": "custom.fillOpacity", "value": 0},
         {"id": "custom.stacking", "value": {"mode": "none"}}]


def tile(title, what, unit, expr, bad=None, color=CRITICAL, empty=NO_JOURNAL, names=None, below=False, words=None):
    """One number of this moment. It changes its color at the value where the alert comes, which
    is usually above it."""
    assert len(title) <= 16, f"a laptop's screen cuts the title {title!r} off"
    first, then = (color, GOOD) if below else (GOOD, color)
    steps = [{"color": "text" if bad is None else first, "value": None}] + ([] if bad is None else [{"color": then, "value": bad}])
    queries = [(n, f'{expr}{{mode="{n}"}} == 1', c) for n, c in names] if names else [("", expr, None)]
    return panel("stat", title, what, unit, empty, queries, {"reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "value", "graphMode": "none", "textMode": "name" if names else "value"},
                 now=True, thresholds={"mode": "absolute", "steps": steps}, color={"mode": "thresholds"},
                 mappings=[{"type": "value", "options": {str(value): {"text": text} for value, text in words}}] if words else [])


def lines(title, what, unit, empty, *queries, stacked=False, columns=False, top=None, **more):
    """How something has changed. The legend holds the newest and the highest value of each line.
    Below the picture there is room for three of them. The picture reaches up to top, or higher if a value does."""
    queries = [(name, expr, color[0] if color else SERIES[i]) for i, (name, expr, *color) in enumerate(queries)]
    custom = {"drawStyle": "bars" if columns else "line", "lineWidth": 0 if columns else 2, "fillOpacity": 80 if columns else 25 if stacked else 0, "barWidthFactor": 0.6, "showPoints": "auto",
              "pointSize": 4, "spanNulls": False, "axisSoftMin": 0, "axisSoftMax": 1 if columns else top, "stacking": {"mode": "normal" if stacked else "none", "group": "A"}}
    out = panel("timeseries", title, what, unit, empty, queries,
                {"legend": {"displayMode": "table", "placement": "right" if len(queries) > 3 else "bottom", "calcs": ["lastNotNull", "max"]}, "tooltip": {"mode": "multi", "sort": "none"}},
                custom, min=0, **more)
    if columns:
        out["interval"] = "1h"
    return out


def bars(title, what, unit, empty, queries):
    """Values of this moment, one below the other. Without a color, Grafana makes everything above 80 red."""
    return panel("bargauge", title, what, unit, empty, [(name, expr, None) for name, expr in queries],
                 {"displayMode": "basic", "orientation": "horizontal", "valueMode": "text", "namePlacement": "left", "showUnfilled": False, "sizing": "manual", "minVizHeight": 16, "maxVizHeight": 22,
                  "reduceOptions": {"calcs": ["lastNotNull"]}}, now=True, min=0, color={"mode": "fixed", "fixedColor": BLUE})


def states(title, what, empty, words, queries):
    """When each of these was in which state, one row for each."""
    values = {str(value): {"text": text, "color": color, "index": i} for i, (value, text, color) in enumerate(words)}
    return panel("state-timeline", title, what, "none", empty, [(*q, None) for q in queries],
                 {"showValue": "never", "rowHeight": 0.7, "mergeValues": True, "legend": {"displayMode": "list", "placement": "bottom", "showLegend": True}, "tooltip": {"mode": "single"}},
                 {"lineWidth": 0, "fillOpacity": 85}, mappings=[{"type": "value", "options": values}], color={"mode": "fixed", "fixedColor": GRAY})


def firing():
    keep = {"alertname": "Alert", "severity": "How serious", "surface": "What is affected", "owner": "Who acts", "subject": "For"}
    subject = 'label_join(ALERTS{alertstate="firing", alertname!="Watchdog"}, "subject", " ", "process", "service", "loop", "tenant", "state", "figures", "part")'
    out = panel("table", "What fires", "Alerts that fire now. docs/runbooks/alerts.md has a section for each name.", "none", "Nothing fires",
                [("", f"max by ({', '.join(keep)}) ({subject})", None)], {"cellHeight": "sm", "showHeader": True}, now=True, table=True)
    out["transformations"] = [{"id": "organize", "options": {"excludeByName": {"Time": True, "Value": True}, "renameByName": keep, "indexByName": {n: i for i, n in enumerate(keep)}}}]
    return out


def usage(title, what, metric, names, most, limit, unit):
    label, names = names
    return lines(title, what, unit, "None of them answers", *((n, f'sum({metric[0]}{{{label}="{n}"}}{metric[1]})') for n in names), (most, f"vector({limit})", "text"), stacked=True)


NO_COPIES = "The backup process does not answer"
PROCESSES = ("process", ("platform-api", "git-worker", "merge-service", "status-observer", "backup", "portal"))
PARTS = ("part", ("prometheus", "alertmanager", "probes", "grafana"))

HEALTH = [
    (4, 4, tile("Critical alerts", "Alerts that fire now and need somebody at once.", "none", 'count(ALERTS{alertstate="firing", severity="critical"}) or vector(0)', 1, empty="Prometheus does not answer")),
    (4, 4, tile("New work", "open: the platform takes requests. restricted: it takes none until an operator opens it. recovery: it was restored and is not checked yet.", "none",
                "sanad_write_mode", names=(("open", GOOD), ("restricted", CRITICAL), ("recovery", CRITICAL)))),
    (4, 4, tile("Failed requests", "The share of the last hour's requests that failed through a fault of the platform. A request that the platform refuses for a reason is not one of them.", "percentunit",
                f"(sum(increase(sanad_api_answers_total{{{FAILED}}}[1h])) or vector(0)) / clamp_min(sum(increase(sanad_api_answers_total[1h])), 1)", 0.05, empty="The API does not answer")),
    (4, 4, tile("Oldest job", "How long the oldest unfinished job of the Git worker has existed. A job makes the proposal for a request or closes one.", "s", "max(sanad_job_age_seconds)", 300)),
    (4, 4, tile("Apps in trouble", "Apps that are Degraded, Blocked or Unknown, of all tenants.", "none", f'sum(sanad_apps{{status=~"Degraded|Blocked|Unknown"}}) or {ZERO}', 1)),
    (4, 4, tile("Oldest status", "Time since the observer has looked at the app that was not looked at for longest. An app counts as Unknown after 30 seconds.", "s",
                f"max(sanad_observation_age_seconds) or {ZERO}", 30)),
    (14, 12, states("What answers", "One row for each process of the platform, each service it needs, the application controller with its second replica, and each part of the monitoring. The API can answer "
                    "and still be unable to work, for example without the journal.", "Prometheus did not run",
                    ((1, "answers", GOOD), (0, "does not answer", CRITICAL)),
                    (("{{process}}", 'up{job="platform"}'), ("{{service}} can work", 'probe_success{job="services", service="platform-api"}'), ("{{service}}", 'probe_success{job="services", service!="platform-api"}'),
                     ("application-controller", f'max(up{{job="controller"}}) or {NO_POD}'), ("its second replica", f'clamp(sum(up{{job="controller"}}) - 1, 0, 1) or {NO_POD}'), ("{{part}}", 'up{job="monitoring"}')))),
    (10, 12, firing()),
    (12, 9, lines("Answers of the API", "worked: the request was carried out. refused: the platform said no for a reason, for example a missing right. failed: through a fault of the platform.", "reqpm",
                  "The API does not answer", ("worked", rate('sanad_api_answers_total{outcome="ok"}')),
                  ("refused", rate('sanad_api_answers_total{outcome!~"ok|internal_error|dependency_unavailable"}'), GRAY), ("failed", rate(f"sanad_api_answers_total{{{FAILED}}}"), CRITICAL))),
    (12, 9, lines("How long an answer takes", "95 of 100 answers come within this time, each point over five minutes. The broken lines are the limits of docs/measurement-protocol.md.", "s",
                  "Nobody has asked the API for five minutes", ("reading", within('sanad_api_answer_seconds_bucket{route=~"GET .*"}')),
                  ("asking for a change", within('sanad_api_answer_seconds_bucket{route!~"GET .*|unknown"}')), ("limit for reading", "vector(0.3)", "text"), ("limit for a change", "vector(0.5)", "text"))),
    (12, 9, bars("Time since each kind of work last came to its end", "Work that the processes repeat every few seconds, or every five minutes for images, copies and lifecycles. For work that is done for each tenant, the "
                 "tenant that has waited longest.", "s", "No process answers", [("{{process}}: {{loop}}", "max by (process, loop) (time() - sanad_loop_finished_timestamp_seconds)")])),
    (12, 9, lines("Attempts of the Git worker", "finished: the job is done. to be repeated: something did not answer, and the job comes back after a while.", "opm", "The Git worker does not answer",
                  ("finished", rate('sanad_job_attempts_total{outcome="finished"}')), ("to be repeated", rate('sanad_job_attempts_total{outcome="repeat"}'), ORANGE))),
    (12, 8, lines("Rounds of the application controller", "In a round, the controller compares one app with the cluster and corrects what differs. A round that failed is repeated.", "opm",
                  "No replica of the controller answers", ("all", rate('controller_runtime_reconcile_total{job="controller"}')), ("failed", rate('controller_runtime_reconcile_errors_total{job="controller"}'), CRITICAL))),
    (12, 8, lines("How long the application controller needs", "95 of 100 changes wait no longer than this in the queue, and 95 of 100 rounds take no longer than this. Each point covers five minutes.", "s",
                  "No replica of the controller answers", ("in the queue", within('workqueue_queue_duration_seconds_bucket{job="controller"}')),
                  ("the round itself", within('controller_runtime_reconcile_time_seconds_bucket{job="controller"}')))),
    (12, 8, usage("Memory of the platform's processes", "Together they may take 512 MB.", ("process_resident_memory_bytes", ""), PROCESSES, "limit for all together", 512 << 20, "bytes")),
    (12, 8, usage("Processor time of the platform's processes", "1 is one processor core. Without load, they may take 0.2 together.", ("rate(process_cpu_seconds_total", "[$__rate_interval])"), PROCESSES,
                  "limit without load", 0.2, "none")),
    (12, 8, usage("Memory of the monitoring", "Together these four may take 1 GB.", ("process_resident_memory_bytes", ""), PARTS, "limit for all together", 1 << 30, "bytes")),
    (12, 8, lines("Size of the journal", "The database with all requests, decisions and events. It only grows.", "bytes", NO_JOURNAL, ("journal", "max(sanad_journal_bytes)"), top=100 << 20)),
    (12, 8, lines("Memory that this computer has left", "Below the broken line a warning comes.", "bytes", NO_COPIES,
                  ("left", 'sanad_free_bytes{place="memory of this computer"}'), ("least", "vector(1e9)", "text"))),
    (12, 8, lines("Room on the disk of this computer", "Below the broken line an alert comes.", "bytes", NO_COPIES,
                  ("left", 'sanad_free_bytes{place="disk of this computer"}'), ("least", "vector(5e9)", "text"))),
]

RELEASE = [
    (4, 4, tile("On their way", "Changes that are merged and not finished yet.", "none", 'sum(sanad_operations{state=~"Approved|Syncing|Progressing|Blocked|ObservationUnknown"})')),
    (4, 4, tile("In review", "Requests whose proposal nobody has approved yet.", "none", 'sum(sanad_operations{state="AwaitingApproval"})')),
    (4, 4, tile("Longest rollout", "Time since the oldest merge whose operation is still open.", "s", "max(sanad_unfinished_release_age_seconds)", 600, WARNING)),
    (4, 4, tile("Unclear merges", "Merges of which nobody knows yet whether they took place. Nothing else merges for the tenant until that is known.", "none",
                'sum(sanad_operations{state="ReconciliationRequired"})', 1)),
    (4, 4, tile("Outside changes", "Tenants whose main holds something that the platform did not merge.", "none", f"sum(sanad_main_changed_outside) or {ZERO}", 1)),
    (4, 4, tile("Audit delay", "Age of the oldest transaction on the database server that has written something. The audit trail shows no event that is newer.", "s",
                "max(sanad_oldest_write_transaction_seconds)", 120)),
    (4, 4, tile("Not copied yet", "How much of the journal would be lost with this computer now, because it is not in the recovery store yet, apart from the minute that a file of its log needs to be finished.", "s",
                "max(time() - sanad_backup_log_until_timestamp_seconds)", 300, empty=NO_COPIES)),
    (4, 4, tile("Journal's copy", "Time since the newest copy of the whole journal was begun. A new one is made after 24 hours.", "s",
                'max(time() - sanad_backup_newest_timestamp_seconds{copy="journal"})', 26 * 3600, empty=NO_COPIES)),
    (4, 4, tile("Forge's copy", "Time since the newest copy of the whole forge was begun. A new one is made after 24 hours.", "s",
                'max(time() - sanad_backup_newest_timestamp_seconds{copy="forge"})', 26 * 3600, empty=NO_COPIES)),
    (4, 4, tile("Gaps in the log", "Files of the journal's log that a restore would need, and that the recovery store does not have.", "none", "max(sanad_backup_log_files_missing)", 1, empty=NO_COPIES)),
    (4, 4, tile("Room for copies", "What is left on the disk of the recovery store. The copies of a week, the images and the ledger are there.", "bytes",
                'max(sanad_free_bytes{place="disk of the recovery store"})', 5e9, empty="The recovery store does not answer", below=True)),
    (4, 4, tile("Copies elsewhere", "yes: the recovery store is on another computer. no: it is only a folder on this one, and gets lost together with it.", "none", "max(sanad_backup_elsewhere)", 1,
                WARNING, empty=NO_COPIES, below=True, words=((1, "yes"), (0, "no")))),
    (12, 10, bars("Open operations", "How many operations are in each state, in the order in which an operation passes them.", "none", NO_JOURNAL,
                  [(s, f'max(sanad_operations{{state="{s}"}})') for s in OPEN])),
    (12, 10, bars("The longest wait in each state", "How long the operation that has waited longest has been in its state. A review may take days. The states before and after it should pass within minutes.", "s",
                  NO_JOURNAL, [(s, f'max(sanad_operation_state_age_seconds{{state="{s}"}})') for s in OPEN])),
    (12, 9, lines("Operations that ended", "For each hour. worked: Ready, Deleted or Archived. ended before the merge: Rejected, Cancelled or Conflict. failed after the merge: Failed or Degraded. "
                  "replaced: Superseded by a newer change.", "none", NO_JOURNAL,
                  *((name, f'sum(increase(sanad_operations_finished_total{{state=~"{those}"}}[1h]))', color) for name, those, color in (
                      ("worked", "Ready|Deleted|Archived", BLUE), ("ended before the merge", "Rejected|Cancelled|Conflict", GRAY), ("failed after the merge", "Failed|Degraded", CRITICAL),
                      ("replaced", "Superseded", YELLOW))), stacked=True, columns=True, decimals=0)),
    (12, 9, lines("Merges", "Calls to the forge for each hour. refused: the forge or the platform's own rule said no. unclear: the answer got lost, and the merge service finds out what happened.", "none",
                  "The merge service does not answer", *((o, f'sum(increase(sanad_merge_call_seconds_count{{outcome="{o}"}}[1h]))', c) for o, c in (("merged", BLUE), ("refused", GRAY), ("unclear", CRITICAL))),
                  stacked=True, columns=True, decimals=0)),
    (12, 9, lines("Health of the apps", "How many apps have which health, of all tenants. An app is Progressing for a moment whenever its autoscaler adds Pods. Deleted apps are the ones that were taken down.", "none",
                  NO_JOURNAL, *((s, f'sum(sanad_apps{{status="{s}"}}) or {ZERO}', c) for s, c in (
                      ("Ready", GOOD), ("Progressing", BLUE), ("Degraded", CRITICAL), ("Blocked", ORANGE), ("Unknown", GRAY), ("Deleted", AQUA))), stacked=True, decimals=0)),
    (12, 9, lines("How long the forge takes to merge", "95 of 100 merge calls end within this time, each point over an hour.", "s", "Nothing has merged for an hour",
                  ("merge call", "histogram_quantile(0.95, sum by (le) (rate(sanad_merge_call_seconds_bucket[1h])))"))),
    (12, 9, lines("Time since the last comparison with the recovery store", "images and lifecycles: the two lists in the cluster. copies: the copies of the repositories. Each is compared every five minutes, so the "
                  "line rises and falls. Above the broken line an alert comes.", "s", "The merge service does not answer",
                  *((loop, f'max(time() - sanad_loop_finished_timestamp_seconds{{loop="{loop}"}})') for loop in ("images", "lifecycles", "copies")),
                  ("limit for the lists", "vector(900)", "text"), ("limit for the copies", "vector(3600)", "text"))),
    (12, 9, states("What has fired", "One row for each alert that fired, and for how long. Use it to write down when an incident began and ended.", "Nothing has fired",
                   ((2, "critical", CRITICAL), (1, "warning", WARNING)),
                   (("{{alertname}}", '2 * max by (alertname) (ALERTS{alertstate="firing", severity="critical"})'), ("{{alertname}}", 'max by (alertname) (ALERTS{alertstate="firing", severity="warning"})')))),
]

DASHBOARDS = {
    "platform-health": ("Platform health", "Can the platform do its work, and if not, what is in the way?", "now-6h", HEALTH),
    "release-recovery": ("Release and recovery", "Where are the releases, and is everything there that a recovery needs?", "now-24h", RELEASE),
}


def dashboard(uid):
    title, what, since, panels = DASHBOARDS[uid]
    placed, x, y, row = [], 0, 0, 0
    for number, (width, height, content) in enumerate(panels, 1):
        if x + width > 24:
            x, y, row = 0, y + row, 0
        placed.append({"id": number, "gridPos": {"x": x, "y": y, "w": width, "h": height}, **content})
        x, row = x + width, max(row, height)
    others = [{"type": "link", "title": t, "url": f"/d/{u}", "keepTime": False} for u, (t, *_) in DASHBOARDS.items() if u != uid]
    return {"uid": uid, "title": title, "description": what, "tags": ["sanad"], "schemaVersion": 41, "editable": False, "graphTooltip": 1, "refresh": "30s", "time": {"from": since, "to": "now"},
            "timezone": "browser", "links": others, "panels": placed}


if __name__ == "__main__":
    folder = pathlib.Path(sys.argv[1])
    folder.mkdir(parents=True, exist_ok=True)
    for uid in DASHBOARDS:
        (folder / f"{uid}.json").write_text(json.dumps(dashboard(uid), indent=1) + "\n")
