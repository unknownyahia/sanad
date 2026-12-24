#!/usr/bin/env python3
"""M0-12: the recovery store.

    lab/venv/bin/python -B tests/m0/m0_12_recovery_store.py USER@HOST    a computer that SSH reaches with a key
    lab/venv/bin/python -B tests/m0/m0_12_recovery_store.py --trial      a folder on this computer, to try the script

Creates the recovery ledger on the store and measures how long every copy takes: a tenant
repository, a ledger record, an image, the journal and the whole forge. Then it takes the
copies back and starts a registry and a forge from them alone.

The forge stops for its copy, so nothing else may use it meanwhile. The store needs Git.
Everything there goes into one new folder in sanad-recovery, and stays there. A Mac is kept
awake until the script ends.
"""
import contextlib
import json
import statistics
import sys
import tempfile
import time
import uuid

import yaml

import forge
from forge import KEYS, OPERATOR, RUN, Tenant, api, must
from lib import ROOT, check, lock, main, run, until
from store import Store, pipe
from test_ledger import MERGE_FIELDS, Ledger, git

if len(sys.argv) != 2 or sys.argv[1] in ("-h", "--help"):
    sys.exit(__doc__)
address = sys.argv.pop()
STORE = Store(None if address == "--trial" else address, f"m0-12-{RUN}")
there, store = STORE.command, STORE.run
WORK, COSIGN = ROOT / "lab" / "m0" / "store-work" / RUN, ROOT / "lab" / "secrets" / "cosign"
SERVICES = yaml.safe_load((ROOT / "deploy" / "local" / "compose.yaml").read_text())["services"]
BUSYBOX = "busybox:%s@%s" % lock()["image", "busybox"]
MEMBERS = {"dana": "write", "mona": "write", "guest": "write", "git-worker": "read", "merge-service": "write"}
LAB, times, made = {}, {}, []


# --- the copies -------------------------------------------------------------------
def volume(name, *words):
    """The command that runs a program in a Docker volume. It needs no rights on this computer."""
    return ["docker", "run", "--rm", "-i", "--network", "none", "--memory", "256m", "-v", f"{name}:/data", "-w", "/data", BUSYBOX, *words]


@contextlib.contextmanager
def timed(what):
    started = time.monotonic()
    yield
    times.setdefault(what, []).append(time.monotonic() - started)
    print(f"      {what:<48} {times[what][-1]:>6.2f} s", flush=True)


def copy_registry():
    """Copies the files that the store does not have, and checks every new blob there.
    A blob never changes, because its name is its checksum. Only a tag can move."""
    here = [f for f in run(*volume("sanad_registry", "find", ".", "-type", "f")).splitlines() if "/_uploads/" not in f]
    known = set(store("mkdir -p registry && cd registry && find . -type f").splitlines())
    new = [f for f in here if f not in known or f.endswith("/current/link")]
    with tempfile.TemporaryFile() as names:
        names.write("".join(f + "\n" for f in new).encode())
        names.seek(0)
        pipe(volume("sanad_registry", "tar", "-cf", "-", "-T", "-"), there("cd registry && tar -xf - && sync"), names)
    blobs = [f for f in new if f.endswith("/data")]
    sums = store("cd registry && xargs shasum -a 256", stdin="\n".join(blobs)).splitlines() if blobs else []
    assert [line.split()[0] for line in sums] == [f.split("/")[-2] for f in blobs], "a blob arrived with other content"
    return len(blobs)


def container(name, service, folder, port, *more):
    """Starts a second registry or forge on a volume that was filled from the store. Returns its address."""
    s = SERVICES[service]
    env = [word for k, v in s.get("environment", {}).items() for word in ("-e", f"{k}={v}")]
    run("docker", "run", "-d", "--name", name, "--memory", s["mem_limit"], "--memory-swap", s["mem_limit"], *env,
        "-v", f"{name}:{folder}", "-p", f"127.0.0.1::{port}", *more, s["image"])
    return "127.0.0.1:" + run("docker", "port", name, str(port)).splitlines()[0].rsplit(":", 1)[1]


def empty_volume(part):
    name = f"sanad-m012-{RUN}-{part}"
    run("docker", "volume", "create", name)
    made.append(name)
    return name


# --- the checks -------------------------------------------------------------------
@check("the store answers and has Git")
def _():
    system, version = store("uname -sr; git --version").splitlines()[:2]
    free = int(store("df -Pk .").splitlines()[-1].split()[3]) // 2**20
    round_trip = []
    for _ in range(5):
        started = time.monotonic()
        store("true")
        round_trip.append(time.monotonic() - started)
    where = system if STORE.address else "a folder on this computer, so nothing here would survive its loss"
    return f"{where}; {version}; {free} GB free; an empty command takes {statistics.median(round_trip):.2f} s"


@check("the ledger is created on the store, and a record gets there")
def _():
    store("git init -q --bare -b main ledger.git && cd ledger.git && git config receive.denyNonFastForwards true && git config receive.denyDeletes true")
    ledger = LAB["ledger"] = Ledger(WORK / "ledger", STORE.url("ledger.git"), "lab")
    ledger.commit("environment.json", {"environment": "lab"}, "Create the ledger")
    ledger.commit("epoch.json", {"epoch": "1-" + uuid.uuid4().hex}, "First epoch")
    git(ledger.path, "push", "-q", "origin", "HEAD:main")
    for n in range(5):
        operation = str(uuid.uuid4())
        record = {**dict.fromkeys(MERGE_FIELDS, "0" * 40), "operation": operation, "app": f"app-{n}"}
        with timed("one ledger record"):
            head = ledger.record_merge("trial", record)
        assert store("git -C ledger.git rev-parse main") == head
    return f"{statistics.median(times['one ledger record']):.2f} s in the middle of five"


@check("the store refuses a force-push to the ledger, and the deletion of its branch")
def _():
    ledger = LAB["ledger"]
    head, older = ledger.head(), git(ledger.path, "rev-parse", "HEAD~1")
    said = []
    for refs in (f"{older}:main", ":main"):
        out = git(ledger.path, "push", "--force", "origin", refs, check=False)
        reason = [line.strip() for line in out.stderr.splitlines() if "rejected" in line]
        assert out.returncode and reason and store("git -C ledger.git rev-parse main") == head, out.stderr
        said.append(reason[0][reason[0].rindex("("):].strip("()"))
    return "; ".join(said)


@check("a tenant repository is copied, and again after one more merge")
def _():
    forge.accounts(*MEMBERS)
    t = LAB["tenant"] = Tenant(f"m012-{RUN}", MEMBERS)

    def merge(app):
        number, head = t.open_proposal(app)
        must(t.review("mona", number))
        until(lambda: t.proposal(number)["mergeable"], "the forge to call it mergeable", 60, 0.05)
        must(t.merge("merge-service", number, head))
        t.fetch()
    store("git init -q --bare -b main apps.git && cd apps.git && git config receive.denyNonFastForwards true && git config receive.denyDeletes true")
    merge("web")
    with timed("a tenant repository, the first time"):
        t.local.git("push", "-q", STORE.url("apps.git"), "main:main")
    merge("shop")
    with timed("a tenant repository, after one merge"):
        t.local.git("push", "-q", STORE.url("apps.git"), "main:main")
    assert store("git -C apps.git rev-parse main") == t.main()
    number, _ = t.open_proposal("open")                                  # something for the restored forge to show
    must(t.review("mona", number, "REQUEST_CHANGES"))


@check("a signed image is copied with the registry's folder")
def _():
    with timed("every image so far"):
        before = copy_registry()
    tag = f"localhost:5001/approved/demo:m012-{RUN}"
    run("make", "fixture")
    run("docker", "build", "-q", "--label", f"sanad.internal/run=m012-{RUN}", "-t", tag, "-f", "cmd/fixture-service/Dockerfile", "lab/fixture/a")
    run("docker", "push", "-q", tag)
    LAB["image"] = "approved/demo@" + run("docker", "buildx", "imagetools", "inspect", tag, "--format", "{{.Manifest.Digest}}")
    WORK.mkdir(parents=True, exist_ok=True)
    run("cosign", "signing-config", "create", "--out", WORK / "signing-config.json")
    run("cosign", "sign", "--yes", "--key", COSIGN / "release.key", "--signing-config", WORK / "signing-config.json",
        f"localhost:5001/{LAB['image']}", COSIGN_PASSWORD=(COSIGN / "password").read_text().strip())
    with timed("one new image with its signature"):
        blobs = copy_registry()
    return f"{before} blobs first, then {blobs} new ones, all with the right checksum"


@check("the journal's base backup and one file of its log are copied")
def _():
    base = f"base/m012-{RUN}"
    with timed("a base backup of the journal"):
        run("docker", "exec", "sanad-database", "pg_basebackup", "-U", "postgres", "-D", f"/recovery/{base}", "--checkpoint=fast")
    folder = ROOT / "lab" / "recovery" / base
    size = int(run("du", "-sm", folder).split()[0])
    with timed("its copy"):
        pipe(["tar", "-C", str(folder), "-cf", "-", "."], there("mkdir -p base && tar -C base -xf - && sync"))
    run("rm", "-r", folder)
    newest = max((ROOT / "lab" / "recovery" / "wal").glob("*.gz"), key=lambda f: f.stat().st_mtime)
    with timed("one file of its log"):
        with open(newest, "rb") as log:
            pipe(["cat"], there(f"mkdir -p wal && cat >wal/part && sync && mv wal/part wal/{newest.name}"), log)
    return f"{size} MB, and a file of {newest.stat().st_size / 2**20:.1f} MB"


def picture(host):
    """What has to survive a restore: accounts, and for a tenant its people, rule, proposals, reviews and main."""
    get, repo = lambda path: must(api(OPERATOR, "GET", path, host=host)).json, f"/repos/{LAB['tenant'].repo}"
    proposals = get(f"{repo}/pulls?state=all")
    return {"accounts": sorted((u["id"], u["login"], u["is_admin"]) for u in get("/admin/users?limit=50")),
            "people": {who: get(f"{repo}/collaborators/{who}/permission")["permission"] for who in MEMBERS},
            "rule": get(f"{repo}/branch_protections"),
            "proposals": [(p["number"], p["state"], p["merged"], p["head"]["sha"]) for p in proposals],
            "reviews": {p["number"]: [(r["user"]["login"], r["state"], r["commit_id"]) for r in get(f"{repo}/pulls/{p['number']}/reviews")] for p in proposals},
            "main": get(f"{repo}/branches/main")["commit"]["id"]}


def healthy(host):
    return lambda: api(OPERATOR, "GET", "/version", host=host).ok


@check("the whole forge is copied while it is stopped")
def _():
    LAB["before"] = picture(forge.HOST)
    with timed("the forge is away"):
        run("docker", "stop", "sanad-forge")
        try:
            with timed("the forge, stopped, in one file"):
                pipe(volume("sanad_forge", "tar", "-cf", "-", "."), there("cat >forge.part && sync && mv forge.part forge.tar"))
        finally:
            run("docker", "start", "sanad-forge")
            until(healthy(forge.HOST), "the forge", 60, 0.1)
    return f"{int(store('du -k forge.tar').split()[0]) // 1024} MB"


@check("the copied image verifies in a registry that was built from the store alone")
def _():
    name = empty_volume("registry")
    # COPYFILE_DISABLE keeps a Mac from adding files of its own.
    pipe(there("cd registry && COPYFILE_DISABLE=1 tar --format ustar -cf - ."), volume(name, "tar", "-xf", "-"))
    host = container(name, "registry", "/var/lib/registry", 5000).replace("127.0.0.1", "localhost")
    verify = lambda key: run("cosign", "verify", "--key", COSIGN / f"{key}.pub", "--rekor-threshold=0", f"{host}/{LAB['image']}", ok=False)
    until(lambda: verify("release").returncode == 0, "cosign to verify the image", 30, 0.5)
    assert verify("other").returncode, "another key verifies it too"
    return LAB["image"][:40] + ", and not with another key"


@check("a forge that was built from the store alone shows the accounts, the rule and the reviews")
def _():
    name = empty_volume("forge")
    started = time.monotonic()
    pipe(there("cat forge.tar"), volume(name, "tar", "-xf", "-"))
    host = container(name, "forge", "/var/lib/gitea", 3000)
    until(healthy(host), "the restored forge", 90, 0.2)
    took, after = time.monotonic() - started, picture(host)
    forge.save("forge-before.json", LAB["before"])
    forge.save("forge-restored.json", after)
    assert after == LAB["before"], "the restored forge differs, see the two files"
    t, number = LAB["tenant"], max(p[0] for p in after["proposals"])
    refused = api("mona", "POST", f"/repos/{t.repo}/pulls/{number}/merge", {"Do": "merge"}, host=host)
    assert refused.status == 405, refused
    push = t.local.git("push", f"http://mona:{forge.key('mona.token')}@{host}/{t.repo}.git", f"{t.new_commit('direct', parent=t.main())}:refs/heads/main", check=False)
    assert push.returncode and "protected branch" in push.stderr, push.stderr
    return f"{len(after['accounts'])} accounts, ready after {took:.0f} s, and it still refuses a maintainer's merge and push"


@check("all times are recorded")
def _():
    forge.save("times.json", {what: [round(s, 2) for s in found] for what, found in times.items()})
    needed = {"a tenant repository, after one merge", "one ledger record", "one new image with its signature", "the forge, stopped, in one file"}
    assert needed <= set(times), needed - set(times)
    return f"{len(times)} kinds of copies"


if __name__ == "__main__":
    try:
        with STORE.awake():
            main()
    finally:
        for name in made:
            run("docker", "rm", "-f", "-v", name, ok=False)
            run("docker", "volume", "rm", name, ok=False)
