#!/usr/bin/env python3
"""What happened to one operation, from the journal and the logs of all processes, in one list.

    make trace                 the operations that are not finished yet, of all tenants
    make trace ID=...          everything about one of them

The ID of an operation is the thread through the whole platform. Every process writes it into its
log lines, the proposal and the merge commit carry it, and the journal keeps an event for each
step. So one search shows the way of a request through all processes, without a tracing system
that would have to be run and kept.

It only reads. The processes keep their logs for two weeks, the journal keeps its events for good.
"""
import argparse
import datetime
import gzip
import json
import pathlib
import subprocess
import sys

KNOWN = {"time", "level", "msg", "operation", "tenant", "app", "job", "correlation_id"}

OPEN = """
    SELECT jsonb_build_object('id', o.id, 'tenant', t.name, 'app', o.app_name, 'type', o.type, 'state', o.state, 'reason', o.reason,
        'since', (SELECT max(occurred_at) FROM operation_events e WHERE e.operation_id = o.id AND e.from_state IS DISTINCT FROM e.to_state))
    FROM operations o JOIN tenants t ON t.id = o.tenant_id WHERE o.closed_at IS NULL ORDER BY o.created_at"""
ONE = """
    SELECT jsonb_build_object('tenant', t.name, 'app', o.app_name, 'type', o.type, 'state', o.state, 'reason', o.reason, 'requested by', p.name, 'approved by', r.name,
        'merge commit', o.merge_commit, 'closed', o.closed_at,
        'events', (SELECT jsonb_agg(e ORDER BY e.sequence) FROM operation_events e WHERE e.operation_id = o.id))
    FROM operations o JOIN tenants t ON t.id = o.tenant_id LEFT JOIN principals p ON p.id = o.requested_by LEFT JOIN principals r ON r.id = o.reviewer WHERE o.id = :'id'"""


def journal(query, **values):
    """Asks inside the container, where no password is needed, and in a session that cannot write."""
    command = ["docker", "exec", "-i", "-e", "PGOPTIONS=-c default_transaction_read_only=on -c search_path=platform", "sanad-database", "psql", "-U", "postgres", "-d", about.database, "-XAtq",
               "-v", "ON_ERROR_STOP=1", *(a for k, v in values.items() for a in ("-v", f"{k}={v}"))]
    out = subprocess.run(command, input=query + ";", capture_output=True, text=True)
    if out.returncode:
        sys.exit(out.stderr.strip() or "the journal does not answer")
    return [json.loads(line) for line in out.stdout.splitlines()]


moment = datetime.datetime.fromisoformat  # it takes the nanoseconds that Go writes, and drops what is too fine


def logged(operation):
    """The log lines about it. The API names the request that made it, so that one belongs to it as well."""
    lines = []
    for file in sorted(about.logs.glob("*.log")) + sorted(about.logs.glob("*.log.*.gz")):
        with (gzip.open if file.suffix == ".gz" else open)(file, "rt", errors="replace") as log:
            for text in log:
                if text.startswith("{") and (operation in text or "correlation_id" in text):
                    try:
                        lines.append((file.name.split(".")[0], json.loads(text)))
                    except ValueError:
                        continue  # the end of a file that was cut
    requests = {line["correlation_id"] for _, line in lines if line.get("operation") == operation and "correlation_id" in line}
    return [(process, line) for process, line in lines if line.get("operation") == operation or line.get("correlation_id") in requests]


def words(facts):
    return "  ".join(f"{k}={v}" for k, v in facts.items() if v not in (None, "", {}, []))


def ago(text):
    seconds = (datetime.datetime.now(datetime.timezone.utc) - moment(text)).total_seconds()
    return f"{seconds:.0f} s" if seconds < 600 else f"{seconds / 60:.0f} min" if seconds < 36000 else f"{seconds / 3600:.0f} h"


def list_open():
    found = journal(OPEN)
    for o in found:
        print(f"{o['id']}  {o['tenant']}/{o['app']}  {o['type']}  {o['state']} for {ago(o['since'])}  {o['reason'] or ''}")
    print(f"{len(found)} operations are open." if found else "No operation is open.")


def show(operation):
    found = journal(ONE, id=operation)
    if not found:
        sys.exit("The journal has no operation with this ID.")
    events = found[0].pop("events")
    print(words(found[0]))
    lines = [(moment(e["occurred_at"]), "journal", f"{e['to_state']}" if e["from_state"] != e["to_state"] else f"still {e['to_state']}",
              words({"reason": e["reason"], "by": e["actor"], **{k: v for k, v in (e["evidence"] or {}).items() if not isinstance(v, (dict, list))}})) for e in events]
    lines += [(moment(line["time"]), process, line["msg"], words({k: v for k, v in line.items() if k not in KNOWN})) for process, line in logged(operation)]
    lines.sort(key=lambda line: line[0])
    begun = lines[0][0]
    print(f"\nThe first line was at {begun.astimezone():%Y-%m-%d %H:%M:%S}.\n")
    for when, who, what, more in lines:
        print(f"{(when - begun).total_seconds():10.2f} s  {who:<15}  {what}  {more}".rstrip()[:400])
    print("\nTime in each state:")
    steps = [e for e in events if e["from_state"] != e["to_state"]]
    for step, after in zip(steps, steps[1:]):
        print(f"{(moment(after['occurred_at']) - moment(step['occurred_at'])).total_seconds():10.2f} s  {step['to_state']}")


if __name__ == "__main__":
    options = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    options.add_argument("operation", nargs="?", type=str.lower)
    options.add_argument("--database", default="platform")
    options.add_argument("--logs", type=pathlib.Path, default=pathlib.Path(__file__).resolve().parent.parent / "lab" / "platform")
    about = options.parse_args()
    show(about.operation) if about.operation else list_open()
