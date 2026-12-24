#!/usr/bin/env python3
"""Package 4.5: a restore from the copies that `make platform` made yesterday.

    tests/m4/m4_05_restore.py                                     # yesterday's copies, about ten minutes
    tests/m4/m4_05_restore.py --before 2026-12-23T18:00:00Z       # the newest ones from before another time

Needs `make platform` with a recovery store on another computer. It deploys one more release of the
app web in the lab. Then it builds a second database and a second forge beside the lab's, from the
store alone, and puts them together with `make recover`. It compares the result with the lab. The
recovery begins a new epoch, so it works on a copy of the ledger, the mirrors and the images. On
the recovery store, this test only reads.
"""
import argparse
import atexit
import datetime
import json
import os
import re
import sys
import time

import yaml

os.environ["TEST_API"] = "127.0.0.1:8081"                           # the lab's own
from monitoring import lab                                          # noqa: E402
import forge                                                        # noqa: E402
import psycopg                                                      # noqa: E402
from lib import ROOT, check, evidence, main, run, secret, until     # noqa: E402

options = argparse.ArgumentParser()
options.add_argument("--before", type=datetime.datetime.fromisoformat, default=datetime.datetime.now().astimezone().replace(hour=0, minute=0, second=0, microsecond=0))
options = options.parse_args()
sys.argv[1:] = []                                                   # lib.main takes no arguments

STORE = (ROOT / "lab" / "platform" / "store").read_text().strip()
OPERATOR = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10"]
COMPOSE = yaml.safe_load((ROOT / "deploy" / "local" / "compose.yaml").read_text())
NAME, WORK = f"sanad-m405-{forge.RUN}", ROOT / "lab" / "m4" / "restore" / forge.RUN
MERGED = """SELECT id::text, tenant_id::text, app_name, lifecycle_id, type, requested_by::text, recovery_epoch, idempotency_key::text, intent_hash, spec, spec_fingerprint,
            base_release, proposal_head, reviewer::text, policy_version, created_at, merge_commit FROM platform.operations WHERE merge_commit IS NOT NULL"""
times, at = {}, {"database": "127.0.0.1:5432", "forge": forge.HOST}


def journal(where, question, *values):
    with psycopg.connect(f"postgresql://postgres:{secret('database')}@{where}/platform", autocommit=True, connect_timeout=5) as db:
        found = db.execute(question, values)
        return found.fetchall() if found.description else []


def ask(path, host):
    return forge.must(forge.api(forge.OPERATOR, "GET", path, password=secret("forge-admin"), host=host)).json


def pages(path, host):
    found, page = [], 1
    while more := ask(f"{path}{'&' if '?' in path else '?'}limit=50&page={page}", host):
        found, page = found + more, page + 1
    return found


def make(what, code=0, **names):
    """A command of the runbook, for the restored services and the copy of the recovery store. The lab's Argo CD goes on."""
    out = run("make", what, ok=False, **{"RECOVERY_STORE": WORK / "store", "WORK": WORK, "FORGE_COPY": WORK / "forge-copy", "FORGE": f"http://{at['forge']}", "SYNCS": "-l nothing=nothing",
                                          "JOURNAL": f"postgres://sanad_operator@{at['database']}/platform", **names})
    with open(evidence("runbook.txt"), "a") as log:
        log.write(f"$ make {what}{''.join(f' {k}={v!r}' for k, v in names.items() if k in ('REASON', 'INCIDENT'))}\n# exit code {out.returncode}\n{out.stdout}{out.stderr}\n")
    assert out.returncode == code, out.stdout + out.stderr
    return out.stdout


@check("the lab gets one more release today, which the copy of the forge does not have")
def _():
    global released
    [(repository,)] = journal(at["database"], "SELECT repository FROM platform.tenants WHERE name = 'team-alpha'")
    alpha = forge.Tenant.known("team-alpha", repository)
    spec = yaml.safe_load(alpha.local.git("show", "main:apps/web.yaml"))["spec"]
    base = spec.pop("release")["id"]
    del spec["lifecycle"]
    spec["config"]["nonSecret"]["RESTORE_TEST"] = forge.RUN
    dana = lab.Person("dana")
    status, answer = dana.request("/v1/tenants/team-alpha/applications/web/changes", {"baseRelease": base, "spec": spec})
    assert status == 202, answer
    released = answer["id"]
    state = lambda: journal(at["database"], "SELECT state, proposal_number FROM platform.operations WHERE id = %s", released)[0]
    until(lambda: state()[0] == "AwaitingApproval", "the proposal", 60, 0.2)
    number = state()[1]
    until(lambda: alpha.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.2)
    forge.must(alpha.review("mona", number))
    until(lambda: state()[0] == "Ready", "Ready", 180, 0.2)
    return f"rel-{released}"


@check("the store alone fills new volumes, from copies that are old enough")
def _():
    global lost, base, made
    before = options.before.astimezone(datetime.timezone.utc)
    lab.build("backup")
    (WORK / "wal").mkdir(parents=True)
    atexit.register(lambda: run("docker", "volume", "rm", *(f"{NAME}{x}_{s}" for x in ("", "-empty") for s in ("database", "forge")), ok=False))
    started, lost = time.monotonic(), datetime.datetime.now(datetime.timezone.utc)
    images = {s: COMPOSE["services"][s]["image"] for s in ("database", "forge")}
    out = run(lab.BIN / "backup", f"-store={STORE}/backups", f"-log={WORK / 'wal'}", f"-restore={NAME}", f"-before={before:%Y-%m-%dT%H:%M:%SZ}",
              f"-database-image={images['database']}", f"-forge-image={images['forge']}", f"-forge-copy={WORK / 'forge-copy'}", ok=False)
    times["volumes"] = time.monotonic() - started
    evidence("restore.txt").write_text(out.stdout + out.stderr)
    assert out.returncode == 0, out.stdout + out.stderr
    base, made = (datetime.datetime.fromisoformat(line.split(" from ")[1].split(",")[0]) for line in out.stdout.splitlines() if line.startswith("restored "))
    assert max(base, made) < before, (base, made)
    return f"{times['volumes']:.0f} s. The journal is from {base:%d %B %H:%M} UTC with {len(list((WORK / 'wal').iterdir()))} files of its log, and the forge from {made:%d %B %H:%M}"


def services(project, *names):
    """Starts services as `make services` does, beside the lab's. Notes their addresses."""
    ports, file = {"database": 5432, "forge": 3000}, WORK / f"{project}.yaml"
    chosen = {}
    for name in names:
        s = chosen[name] = {k: v for k, v in COMPOSE["services"][name].items() if k != "networks"}
        s |= {"container_name": f"{project}-{name}", "ports": [f"127.0.0.1::{ports[name]}"],
              "volumes": [v.replace("../../lab/recovery:", f"{WORK}:").replace("../../", f"{ROOT}/") for v in s["volumes"]]}
    file.write_text(yaml.safe_dump({"name": project, "services": chosen, "volumes": dict.fromkeys(names)}))
    call = lambda *words, **more: run("docker", "compose", "-f", file, *words, LAB_UID=str(os.getuid()), LAB_GID=str(os.getgid()), **more)
    atexit.register(lambda: call("down", ok=False))
    started = time.monotonic()
    out = call("up", "-d", "--wait", *names, ok=False)
    evidence(f"{project.replace(forge.RUN, 'RUN')}.txt").write_text(out.stdout + out.stderr)
    assert out.returncode == 0 and not re.search("warn|recreate", out.stderr, re.I), out.stderr
    for name in names:
        at[name] = "127.0.0.1:" + run("docker", "port", f"{project}-{name}", str(ports[name])).splitlines()[0].rsplit(":", 1)[1]
    return time.monotonic() - started


@check("the services start with them. The journal reaches up to two minutes before the restore, and nobody can write into it")
def _():
    now = at["database"]
    times["the services"] = services(NAME, "database", "forge")
    then = at["database"]
    until(lambda: journal(then, "SELECT pg_is_in_recovery()") == [(False,)], "the restored database to accept writes", 600, 0.5)
    [(mode, reason, until_)] = journal(then, "SELECT write_mode, mode_reason, restored_until FROM platform.platform_state")
    assert (mode, reason) == ("recovery", "the journal came back from a copy"), (mode, reason)
    # The observer notes the time whenever it has looked at an app. That is a clock inside the journal.
    [(last,)] = journal(then, "SELECT max(observed_at) FROM platform.observations")
    [(newest,)] = journal(then, "SELECT max(number) FROM platform.operation_events")
    for table, limit in (("operation_events", f"number <= {newest}"), ("operations", "closed_at < now() - interval '1 hour'"), ("tenants", "true"), ("principals", "true"), ("memberships", "true"),
                         ("forge_accounts", "true"), ("migrations", "true")):
        question = f"SELECT count(*), md5(string_agg(t::text, '|' ORDER BY t::text)) FROM platform.{table} t WHERE {limit}"
        [one], [two] = journal(then, question), journal(now, question)
        assert one == two, f"{table} differs: {one} and {two}"
        times[table] = one[0]
    # What operators did is the same as well, and the restored journal has noted that it came back from a copy.
    did, had = (dict(journal(where, "SELECT number, t::text FROM platform.operator_events t")) for where in (then, now))
    new = [text for number, text in did.items() if had.get(number) != text]
    assert did.items() >= had.items() and len(new) == 1 and "the journal came back from a copy" in new[0], (new, had.items() - did.items())
    seconds = (lost - last).total_seconds()
    assert seconds < 120 and last <= until_, f"the journal ends {seconds:.0f} s before the restore, and says {until_}"
    return f"after {times['the services']:.0f} s. It ends {seconds:.0f} s before the restore began, and {newest} events are the same"


@check("the forge is as it was when the copy was made: accounts, repositories, rules, proposals and reviews")
def _():
    old = lambda thing: datetime.datetime.fromisoformat(thing) < made
    accounts = [{(u["id"], u["login"], u["is_admin"], u["active"]) for u in pages("/admin/users", host) if old(u["created"])} for host in (at["forge"], forge.HOST)]
    assert accounts[0] == accounts[1] and accounts[0], accounts[0] ^ accounts[1]
    counted, repositories = 0, [r for r, in journal(at["database"], "SELECT repository FROM platform.tenants ORDER BY 1")]
    for repository in repositories:
        seen = []
        for host in (at["forge"], forge.HOST):
            proposals = [p for p in pages(f"/repos/{repository}/pulls?state=all", host) if p["closed_at"] and old(p["updated_at"])]
            seen.append({"rule": ask(f"/repos/{repository}/branch_protections", host),
                         "people": sorted(p["login"] for p in pages(f"/repos/{repository}/collaborators", host)),
                         "proposals": {p["number"]: (p["title"], p["merged"], p["merge_commit_sha"], p["head"]["sha"],
                                                     [(r["user"]["login"], r["state"], r["commit_id"]) for r in ask(f"/repos/{repository}/pulls/{p['number']}/reviews", host)]) for p in proposals}})
        forge.save(f"{repository.replace('/', '-')}.json", {"restored": seen[0], "now": seen[1]})
        assert seen[0] == seen[1], f"{repository} differs, see its file"
        counted += len(seen[0]["proposals"])
    return f"{len(accounts[0])} accounts, {len(repositories)} repositories and {counted} closed proposals with their reviews"


def main_of(repository, host):
    return ask(f"/repos/{repository}/branches/main", host)["commit"]["id"]


def recovered(repositories):
    """After a recovery, both stores hold what the lab holds."""
    differ = {r: (main_of(r, at["forge"]), main_of(r, forge.HOST)) for r in repositories.values() if main_of(r, at["forge"]) != main_of(r, forge.HOST)}
    assert not differ, differ
    one, two = ({row[0]: row for row in journal(where, MERGED)} for where in (at["database"], "127.0.0.1:5432"))
    assert one == two and released in one, {i: (one.get(i), two.get(i)) for i in {*one, *two} if one.get(i) != two.get(i)}
    return len(one)


@check("make recover puts both together with the ledger. Then nothing that was merged is missing")
def _():
    repositories = dict(journal(at["database"], "SELECT name, repository FROM platform.tenants"))
    (WORK / "store").mkdir()
    for name in ("ledger.git", *(f"mirrors/{t}.git" for t in repositories)):
        run("git", "clone", "-q", "--mirror", f"{STORE}/{name}", WORK / "store" / name)
    run("scp", "-q", "-r", *OPERATOR[1:], f"{STORE}/images", WORK / "store")
    epoch = lambda where: json.loads(run("git", "-C", where, "show", "main:epoch.json"))["epoch"]
    before = epoch(WORK / "store" / "ledger.git")
    newest = main_of(repositories["team-alpha"], forge.HOST)
    assert main_of(repositories["team-alpha"], at["forge"]) != newest, "the copy of the forge has the last release already"

    look = make("recover")
    assert "Nothing was changed" in look and main_of(repositories["team-alpha"], at["forge"]) != newest, look
    started = time.monotonic()
    said = make("recover", REASON="the disk with the database and the forge failed", INCIDENT=f"{lost:%Y-%m-%dT%H:%M:%SZ}")
    times["the recovery"] = time.monotonic() - started
    merged = recovered(repositories)
    assert re.search(r"^done: main of team-alpha has \d+ merges again that the forge had lost, from the mirror$", said, re.M), said
    [(mode, now)] = journal(at["database"], "SELECT write_mode, recovery_epoch FROM platform.platform_state")
    assert mode == "restricted" and now == epoch(WORK / "store" / "ledger.git") != before, (mode, now, before)
    assert not (WORK / "forge-copy").exists()
    point = datetime.datetime.strptime(re.search(r"Until (\S+ \S+) UTC, nothing is missing in any store", said)[1], "%Y-%m-%d %H:%M:%S").replace(tzinfo=datetime.timezone.utc)
    assert (lost - point).total_seconds() < 120, point
    evidence("times.json").write_text(json.dumps(times, indent=1))
    return f"{times['the recovery']:.0f} s. {merged} merges are equal in every field, and {(lost - point).total_seconds():.0f} s are lost"


@check("without any copy of the forge, an empty one gets every repository back from its mirror")
def _():
    services(f"{NAME}-empty", "forge")
    names = {"FORGE_CONTAINER": f"{NAME}-empty-forge", "FORGE_TOKEN": WORK / "forge-token", "FORGE": f"http://{at['forge']}"}
    (WORK / "forge-token").write_text(forge.key("platform-operator.token"))                                 # that of the lost one
    said = run("bash", "scripts/forge_admin.sh", **{k: str(v) for k, v in names.items()})                    # make services does that
    assert said.splitlines() == ["platform-operator: created", "platform-operator: has a new token"], said
    repositories = dict(journal(at["database"], "SELECT name, repository FROM platform.tenants"))
    known = journal(at["database"], "SELECT count(*) FROM platform.forge_accounts")[0][0]
    said = make("recover", REASON="the disk with the forge failed, and there was no copy", **names)
    recovered(repositories)
    for tenant in repositories:
        assert f"done: the forge has the repository of {tenant} again, from its mirror" in said and f"to do: run make tenant for {tenant}," in said, said
    # Nobody has an account there, so no approval of a stranger may count.
    assert said.count("because the forge has no such account") == known and journal(at["database"], "SELECT count(*) FROM platform.forge_accounts") == [(0,)], said
    return f"{len(repositories)} repositories, and {known} accounts wait for make tenant"


@check("no output holds a password or a token")
def _():
    text = "".join(file.read_text() for file in lab.lib.EVIDENCE.glob("*") if file.suffix in (".log", ".txt", ".json"))
    hidden = [forge.key(name.name) for name in forge.KEYS.iterdir()] + [secret("forge-admin"), secret("database"), (WORK / "forge-token").read_text().strip()]
    assert not [1 for one in hidden if one in text], "a secret is in the output"


if __name__ == "__main__":
    main()
