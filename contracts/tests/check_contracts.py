#!/usr/bin/env python3
"""Checks that the documents, the schema, the API, the manifests and the fixtures agree.

    pip install pyyaml jsonschema
    python3 contracts/tests/check_contracts.py

Needs no server. Run it after every change to a document or to a contract.
"""
import copy
import datetime
import json
import pathlib
import re
import sys

import jsonschema
import yaml

import reference as ref

HERE = pathlib.Path(__file__).resolve().parent
CONTRACTS, ROOT = HERE.parent, HERE.parent.parent
BASE, LOCAL = ROOT / "deploy" / "base", ROOT / "deploy" / "local"      # what goes into the cluster, and the lab around it
DESIGN, INTERNALS, DEVELOPMENT = ((ROOT / "docs" / name).read_text(encoding="utf-8") for name in ("design.md", "internals.md", "development.md"))
VERSIONS = re.search(r"^## Versions\n(.*?)^## ", DEVELOPMENT, flags=re.S | re.M)[1]
SQL = "\n".join(f.read_text() for f in sorted((ROOT / "migrations").glob("*.sql")))
API = yaml.safe_load((CONTRACTS / "openapi.yaml").read_text())
SCHEMAS = API["components"]["schemas"]
CRD = yaml.safe_load((BASE / "application-crd.yaml").read_text())
CHECKS, results = [], []


def check(name):
    def wrap(fn):
        CHECKS.append((name, fn))
        return fn
    return wrap


def same(left, right, what):
    left, right = set(left), set(right)
    assert left == right, f"{what}: only first {sorted(left - right)}, only second {sorted(right - left)}"


def rows(heading):
    """Cells of the table in design.md that starts with this heading row."""
    lines = DESIGN.split("\n")
    start = next(i for i, line in enumerate(lines) if line.startswith(heading))
    out = []
    for line in lines[start + 2:]:
        if not line.startswith("|"):
            break
        out.append([c.strip() for c in line.strip("|").split(" | ")])
    return out


def ticks(text):
    return re.findall(r"`([^`]+)`", text)


SQL_STATES = dict(re.findall(r"^    \('(\w+)',\s+'(before_merge|merging|after_merge|closed)'\)", SQL, flags=re.M))
SQL_MOVES = {(a, b) for a, b in re.findall(r"^    \('(\w+)', '(\w+)',\s+'\{", SQL, flags=re.M)}


@check("the design, the schema and the API list the same operation states")
def _():
    held = [s for row in rows("| Open state |") for s in ticks(row[0])]
    final = [s for row in rows("| Final state |") for s in ticks(row[0])]
    same(held + final, SQL_STATES, "design and schema")
    same(final, [s for s, phase in SQL_STATES.items() if phase == "closed"], "final states")
    assert SCHEMAS["OperationState"]["enum"] == list(SQL_STATES), "the API enum differs from the schema"
    health = re.search(r"CREATE TABLE observations.*?CHECK \(status IN \((.*?)\)\)", SQL, flags=re.S)[1]
    same(re.findall(r"'(\w+)'", health), SCHEMAS["Application"]["properties"]["health"]["properties"]["status"]["enum"], "health")
    return f"{len(SQL_STATES)} states"


@check("the design and the schema allow the same state changes")
def _():
    from_design = set()
    for row in rows("| Open state |"):
        for here in ticks(row[0]):
            from_design |= {(here, there) for there in ticks(row[1]) if there in SQL_STATES and there != here}
    same(from_design, SQL_MOVES, "design and schema")
    diagram = re.search(r"~~~mermaid\nstateDiagram-v2\n(.*?)~~~", DESIGN, flags=re.S)[1]
    drawn = {(a, b) for a, b in re.findall(r"(\w+) --> (\w+)", diagram) if a in SQL_STATES and b in SQL_STATES}
    assert drawn <= SQL_MOVES, f"the diagram shows changes that are not allowed: {drawn - SQL_MOVES}"
    return f"{len(SQL_MOVES)} changes"


@check("error codes match between the design and the API, and the database returns no unknown code")
def _():
    in_design, statuses = {}, re.compile(r"^\d{3}$")
    for row in rows("| HTTP status |"):
        codes = [c for c in ticks(row[1]) if re.fullmatch(r"[a-z_]+", c) and c != "state"]
        for code in codes:
            in_design.setdefault(code, set()).update(c for c in ticks(row[0]) if statuses.match(c))
    in_api = {c: s for c, s in re.findall(r"^\| `(\w+)` \| (\d{3}) \|", SCHEMAS["ProblemCode"]["description"], flags=re.M)}
    same(in_design, in_api, "design and API")
    assert sorted(in_api) == sorted(SCHEMAS["ProblemCode"]["enum"]), "the API's code table and enum differ"
    for code, status in in_api.items():
        assert status in in_design[code], f"{code} is {status} in the API and {in_design[code]} in the design"
    accept = SQL[SQL.index("CREATE FUNCTION accept_operation"):SQL.index("-- The two rivals")]
    returned = set(re.findall(r"'(\w+)'::text", accept)) - {"created", "replayed"}
    assert returned <= set(in_api), f"unknown codes {returned - set(in_api)}"
    responses = API["components"]["responses"]
    for name, status in (("Conflict", "409"), ("Inadmissible", "422"), ("Unavailable", "503")):
        same(ticks(responses[name]["description"]), [c for c, s in in_api.items() if s == status], f"{name} response")
    return f"{len(in_api)} codes"


@check("every reason has a meaning, and the schema uses only listed reasons")
def _():
    reasons = SCHEMAS["ReasonCode"]
    same(re.findall(r"^\| `(\w+)` \|", reasons["description"], flags=re.M), reasons["enum"], "table and enum")
    assert "closed_by_maintainer" in SQL and "closed_by_maintainer" in reasons["enum"]


@check("the Application resource and the API's normalized spec are the same shape")
def _():
    def strip(node):
        if isinstance(node, dict):
            return {k: strip(v) for k, v in node.items() if not k.startswith("x-kubernetes")}
        return [strip(v) for v in node] if isinstance(node, list) else node
    crd = strip(CRD["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"])
    for generated in ("lifecycle", "release"):
        del crd["properties"][generated]
        crd["required"].remove(generated)
    api = copy.deepcopy(SCHEMAS["ApplicationSpec"])
    assert json.dumps(crd, sort_keys=True) == json.dumps(api, sort_keys=True), "the two schemas differ"
    columns = {c["name"]: c["jsonPath"] for c in CRD["spec"]["versions"][0]["additionalPrinterColumns"]}
    assert columns["Release"] == ".status.release.id", "kubectl would show a new release beside the Ready of the one before"


@check("the fixtures are in normal form and their expected output is current")
def _():
    schema = {**SCHEMAS["ApplicationSpec"], "additionalProperties": False}
    for name in ref.names():
        spec = copy.deepcopy(ref.load(name)["spec"])
        del spec["lifecycle"], spec["release"]
        jsonschema.validate(spec, schema)
        assert ref.normalize(spec) == spec, f"{name} is not in normal form"
        path = ref.FIXTURES / "expected" / f"{name}.yaml"
        assert path.read_text() == ref.expected_text(name), f"run reference.py --write for {name}"
    first, second, third = (ref.load(n) for n in ("a-first", "b", "a-again"))
    assert ref.fingerprint(first["spec"]) == ref.fingerprint(third["spec"]) != ref.fingerprint(second["spec"])
    assert len({a["spec"]["release"]["id"] for a in (first, second, third)}) == 3
    prints = [ref.rendered_fingerprint(ref.render(a)) for a in (first, second, third)]
    assert len(set(prints)) == 3, "the rendered resources must differ, because the release ID is part of them"


@check("a short request normalizes to release A, and values with no exact normal form are refused")
def _():
    short = {"image": ref.load("a-first")["spec"]["image"], "port": 8080, "scaling": {"replicas": 3},
             "resources": {"requests": {"cpu": "0.1", "memory": "128Mi"}, "limits": {"cpu": "0.5", "memory": "0.25Gi"}},
             "config": {"nonSecret": {"LOG_LEVEL": "info"}}}
    jsonschema.validate(short, SCHEMAS["ApplicationSpecInput"])
    want = copy.deepcopy(ref.load("a-first")["spec"])
    del want["lifecycle"], want["release"]
    assert ref.normalize(short) == want and ref.normalize(ref.normalize(short)) == want
    for cpu, memory in (("0.0001", "1Mi"), ("1", "100M"), ("0", "1Mi"), ("-1", "1Mi"), ("1", "1Xi")):
        bad = copy.deepcopy(short)
        bad["resources"]["requests"] = {"cpu": cpu, "memory": memory}
        try:
            ref.normalize(bad)
        except ref.InvalidSpec:
            continue
        raise AssertionError(f"accepted {cpu}, {memory}")


@check("a request has to have the form of every value that normalizing takes over as it is, so all such mistakes are found at once")
def _():
    kinds, seen = ("type", "maxLength", "pattern", "minimum", "maximum", "enum", "maxItems", "maxProperties"), []

    def compare(asked, kept, place):
        if place.startswith("resources."):
            return                                      # an amount can be written in many ways
        assert {k: asked.get(k) for k in kinds} == {k: kept.get(k) for k in kinds}, f"{place} has another form in a request"
        seen.append(place)
        for name in asked.get("properties", {}):
            compare(asked["properties"][name], kept["properties"][name], f"{place}.{name}".lstrip("."))
        if "items" in asked:
            compare(asked["items"], kept["items"], place + "[]")
    compare(SCHEMAS["ApplicationSpecInput"], SCHEMAS["ApplicationSpec"], "")
    assert {"image", "port", "health.startupPath", "scaling.replicas", "config.secretRefs[].env", "exposure"} <= set(seen), seen


def serving(fixture="a-first"):
    """Everything readiness() looks at, for a release with all of its replicas proven."""
    app = ref.load(fixture)
    app["metadata"].update(uid="app-uid", generation=4)
    app["status"] = {"observedGeneration": 4, "release": {"id": app["spec"]["release"]["id"]}}
    count = app["spec"]["scaling"].get("replicas") or app["spec"]["scaling"]["minReplicas"]
    deployment = ref.render(app)[0]
    deployment["metadata"].update(uid="deployment-uid", generation=7)
    deployment["spec"]["replicas"] = count
    deployment["status"] = {"observedGeneration": 7, "replicas": count, "updatedReplicas": count, "availableReplicas": count}
    notes = deployment["spec"]["template"]["metadata"]["annotations"]

    def owned(owner, **more):
        return {"ownerReferences": [{"controller": True, "uid": owner}], **more}
    sets = [{"metadata": owned("deployment-uid", uid="set-uid"),
             "spec": {"replicas": count, "template": {"metadata": {"annotations": dict(notes)}}}}]
    pods = [{"metadata": owned("set-uid", annotations=dict(notes)),
             "status": {"conditions": [{"type": "Ready", "status": "True"}]}} for _ in range(count)]
    argo = {"status": {"reconciledAt": "2026-01-01T00:00:00Z", "sync": {"revision": "merge"}, "operationState": {"phase": "Failed"},
                       "resources": [{"group": ref.GROUP, "kind": "Application", "name": app["metadata"]["name"], "status": "Synced"}]}}
    release = {"lifecycle_id": app["spec"]["lifecycle"]["id"], "release_id": app["spec"]["release"]["id"],
               "fingerprint": ref.fingerprint(app["spec"]), "revisions": ["merge"]}
    return {"release": release, "argo": argo, "app": app, "deployment": deployment, "replica_sets": sets, "pods": pods,
            "now": "2026-01-01T00:00:30Z"}


def put(seen, changes):
    """Returns a copy with other values in some places."""
    seen = copy.deepcopy(seen)
    for path, value in changes:
        place = seen
        for key in path[:-1]:
            place = place[key]
        place[path[-1]] = value
    return seen


def judge(seen):
    return ref.readiness(**{**seen, "now": datetime.datetime.fromisoformat(seen["now"])})


OTHER = {ref.RELEASE: "rel-other", ref.FINGERPRINT: "v1:other"}
ELSEWHERE = [{"controller": True, "uid": "someone-else"}]
# What is wrong: the fixture, the state that has to follow, and the changes that make it so. The Go
# tests read them from internal/application/testdata/readiness.json.
GAPS = {
    "the observation is 31 seconds old": ("a-first", "unknown", [(("argo", "status", "reconciledAt"), "2025-12-31T23:59:59Z")]),
    "the app's own entry is OutOfSync": ("a-first", "syncing", [(("argo", "status", "resources", 0, "status"), "OutOfSync")]),
    "the app has no entry": ("a-first", "syncing", [(("argo", "status", "resources"), [])]),
    "Argo CD is at another revision": ("a-first", "syncing", [(("argo", "status", "sync", "revision"), "older")]),
    "the live spec is another release": ("a-first", "syncing", [(("app", "spec", "release", "id"), "rel-other")]),
    "the live spec has other content": ("a-first", "syncing", [(("app", "spec", "port"), 9090)]),
    "the live spec is another lifecycle": ("a-first", "syncing", [(("app", "spec", "lifecycle", "id"), "lc-other")]),
    "the controller has not seen this generation": ("a-first", "progressing", [(("app", "status", "observedGeneration"), 3)]),
    "the controller reported another release": ("a-first", "progressing", [(("app", "status", "release", "id"), "rel-other")]),
    "there is no Deployment": ("a-first", "progressing", [(("deployment",), None)]),
    "the Deployment has another owner": ("a-first", "progressing", [(("deployment", "metadata", "ownerReferences"), ELSEWHERE)]),
    "the Deployment has another release": ("a-first", "progressing", [(("deployment", "spec", "template", "metadata", "annotations"), OTHER)]),
    "the Deployment controller is behind": ("a-first", "progressing", [(("deployment", "status", "observedGeneration"), 6)]),
    "a replica is not updated": ("a-first", "progressing", [(("deployment", "status", "updatedReplicas"), 2)]),
    "a replica is not available": ("a-first", "progressing", [(("deployment", "status", "availableReplicas"), 2)]),
    "an old replica is still running": ("a-first", "progressing", [(("deployment", "status", "replicas"), 4)]),
    "the ReplicaSet has another owner": ("a-first", "progressing", [(("replica_sets", 0, "metadata", "ownerReferences"), ELSEWHERE)]),
    "one Pod has another release": ("a-first", "progressing", [(("pods", 1, "metadata", "annotations"), OTHER)]),
    "one Pod has another owner": ("a-first", "progressing", [(("pods", 1, "metadata", "ownerReferences"), ELSEWHERE)]),
    "one Pod is stopping": ("a-first", "progressing", [(("pods", 1, "metadata", "deletionTimestamp"), "2026-01-01T00:00:00Z")]),
    "one Pod is not Ready": ("a-first", "progressing", [(("pods", 1, "status", "conditions", 0, "status"), "False")]),
    "the autoscaler has not reached its minimum": ("auto-scaling", "progressing", [
        (("deployment", "spec", "replicas"), 1),
        (("deployment", "status"), {"observedGeneration": 7, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1})]),
}


@check("each missing piece of evidence alone keeps a release from being Ready")
def _():
    for fixture in ("a-first", "auto-scaling"):
        assert judge(serving(fixture)) == ("ready", ""), judge(serving(fixture))
    for what, (fixture, state, changes) in GAPS.items():
        got = judge(put(serving(fixture), changes))
        assert got[0] == state, f"{what}: {got}"
    return f"{len(GAPS)} cases"


@check("every operation that starts work takes a key and an epoch, and every route has a unique name")
def _():
    names, starts = [], 0
    for path, item in API["paths"].items():
        for method, op in item.items():
            if method not in ("get", "post", "put"):
                continue
            names.append(op["operationId"])
            assert op.get("summary"), f"{method} {path} has no summary"
            if "202" in op["responses"] and path.startswith("/v1/tenants/"):
                refs = {p.get("$ref", "").split("/")[-1] for p in op["parameters"]}
                assert {"IdempotencyKey", "RecoveryEpoch"} <= refs, f"{method} {path}"
                starts += 1
    assert len(names) == len(set(names)) and starts == 5
    return f"{len(names)} routes, {starts} start an operation"


@check("the manifests use one API group and the settings the design requires")
def _():
    docs = [d for f in sorted(BASE.glob("*.yaml")) for d in yaml.safe_load_all(f.read_text()) if d]
    pick = {(d["kind"], d["metadata"]["name"]): d for d in docs if "metadata" in d}
    assert CRD["metadata"]["name"] == f"applications.{ref.GROUP}"
    settings = pick["ConfigMap", "argocd-cm"]["data"]
    assert settings["application.sync.impersonation.enabled"] == settings["application.sync.impersonation.enforced"] == "true"
    for rule in pick["ClusterRole", "argocd-application-controller"]["rules"]:
        assert set(rule["verbs"]) <= {"get", "list", "watch"}, "Argo CD's own account can write"
    default = pick["AppProject", "default"]["spec"]
    assert default["destinations"] == [] and default["sourceRepos"] == []
    project = pick["AppProject", "tenant-TENANT"]["spec"]
    assert len(project["destinationServiceAccounts"]) == 1 and "*" not in json.dumps(project)
    # The name of the repository comes from the journal. One made of the tenant's name could be guessed.
    source = pick["Application", "tenant-TENANT"]["spec"]["source"]["repoURL"]
    assert project["sourceRepos"] == [source] and "/REPOSITORY.git" in source and "TENANT" not in source, source
    sync = pick["Application", "tenant-TENANT"]["spec"]["syncPolicy"]
    assert sync["automated"]["prune"] is False and sync["retry"]["limit"] == -1 and sync["retry"]["refresh"] is True
    for d in docs:
        if d["kind"] == "ValidatingAdmissionPolicy":
            assert d["spec"]["failurePolicy"] == "Fail"
    hard = pick["ResourceQuota", "tenant-quota"]["spec"]["hard"]
    quota = {k: int(v) for k, v in re.findall(r"quota_(\w+)\s+integer NOT NULL DEFAULT (\d+)", SQL)}
    assert quota == {"pods": int(hard["pods"]), "cpu_millicores": int(hard["requests.cpu"]) * 1000,
                     "memory_mebibytes": int(hard["requests.memory"].removesuffix("Gi")) * 1024}, "the two quotas differ"


@check("the forge's rule: only the merge service merges, nobody pushes, and only maintainers approve")
def _():
    rule = json.loads((CONTRACTS / "forge-rule.json").read_text())
    assert rule["rule_name"] == "{main}", "with a plain name, an administrator can rename the branch and takes the rule along"
    assert rule["enable_push"] is False and rule["apply_to_admins"] is True
    assert rule["enable_merge_whitelist"] is True and rule["merge_whitelist_usernames"] == ["merge-service"]
    assert rule["required_approvals"] == 1 and rule["ignore_stale_approvals"] is True
    assert rule["enable_approvals_whitelist"] is True and rule["approvals_whitelist_username"] == ["MAINTAINERS"]
    assert rule["block_on_outdated_branch"] is False, "proposals start from the app's base release, so they are usually behind main"
    # Whoever repairs the rule sets only what stands here. So every other way past it has to stand here too.
    others = ("enable_push_whitelist", "push_whitelist_usernames", "push_whitelist_teams", "push_whitelist_deploy_keys", "merge_whitelist_teams",
              "approvals_whitelist_teams", "protected_file_patterns", "unprotected_file_patterns")
    assert not any(rule[name] for name in others), "a second way to push, merge or approve is open"


@check("the lab's database has the settings that internals.md shows")
def _():
    compose = yaml.safe_load((LOCAL / "compose.yaml").read_text(encoding="utf-8"))
    used = dict(word.replace("$$", "$").split("=", 1) for word in compose["services"]["database"]["command"] if "=" in word)
    for name in ("archive_mode", "archive_timeout", "archive_command", "idle_in_transaction_session_timeout"):
        shown = re.search(rf"^{name} = '?(.*?)'?$", INTERNALS, re.M)
        assert shown and shown[1] == used[name], f"{name} differs"


@check("the documents have the values that the files use, and every name they mention exists")
def _():
    files = {f.name: f.read_text(encoding="utf-8") for f in (*CONTRACTS.rglob("*"), *BASE.glob("*"), *(ROOT / "migrations").glob("*"))
             if f.is_file() and f.suffix in (".sql", ".yaml", ".json", ".py")}
    for words, name, text in (
            ("at most 7 days old", "0001_journal.sql", "DEFAULT '7 days'"), ("72 hours for review", "0001_journal.sql", "DEFAULT '72 hours'"),
            ("15 minutes for the rollout", "0001_journal.sql", "DEFAULT '15 minutes'"),
            ("300 seconds for `progressDeadlineSeconds`", "reference.py", '"progressDeadlineSeconds": 300'),
            ("`sanad.internal`, from the product's name", "application-crd.yaml", "group: sanad.internal"),
            ("polls every 10 seconds", "argocd.yaml", "timeout.reconciliation: 10s"), ("After 30 seconds", "reference.py", "fresh_for=30"),
            ("After 30 seconds", "0001_journal.sql", "DEFAULT '30 seconds'"),
            ("By itself, without asking the API server", "tenant.yaml", "compare-options: ServerSideDiff=false"),
            ("Without limit, at most 30 seconds apart", "tenant.yaml", "limit: -1"), ("at most 30 seconds apart", "tenant.yaml", "maxDuration: 30s")):
        assert words in DESIGN, f"design.md no longer says {words!r}"
        assert text in files[name], f"{name} no longer has {text!r}"
    everything = "\n".join(files.values())
    prose = re.sub(r"^~~~.*?^~~~", "", "\n".join((DESIGN, INTERNALS, DEVELOPMENT)), flags=re.S | re.M)
    used = {t for t in ticks(prose) if re.fullmatch(r"[a-z]+(_[a-z0-9]+)+", t)}
    assert used, "no names found"
    missing = {t for t in used if t not in everything and t not in ("pg_receivewal", "pg_basebackup", "pg_stat_archiver")}     # PostgreSQL's own
    assert not missing, f"unknown names {sorted(missing)}"
    roles = {t for t in used if t.startswith("platform_")}
    same(roles, {"platform_" + p for p in re.search(r"FOREACH process IN ARRAY ARRAY\[(.*?)\]", SQL)[1].replace("'", "").split(", ")}, "database roles")
    return f"{len(used)} names"


@check("development.md, the Makefile, setup.sh and kind.yaml name the same versions, and every command exists")
def _():
    make, setup = (ROOT / "Makefile").read_text(), (ROOT / "setup.sh").read_text()
    kind = (LOCAL / "kind.yaml").read_text()

    def found(pattern, text):
        return re.search(pattern, text, flags=re.M)[1]
    node, kind_version, kubectl = found(r"kindest/node:v(\d+\.\d+)", kind), found(r"^KIND=(.+)", setup), found(r"^KUBECTL=(.+)", setup)
    want = {"Kubernetes": f"{node}, through kind {kind_version}, with kubectl {kubectl}",
            "Argo CD": found(r"/argo-cd/v([\d.]+)/", make), "Network plugin": "Calico " + found(r"/calico/v([\d.]+)/", make),
            "Go": found(r"^GO=(.+)", setup), "Database": "PostgreSQL " + found(r"postgres:([\d.]+)", make),
            "Signatures": "cosign " + found(r"^COSIGN=(.+)", setup)}
    table = dict(re.findall(r"^\| ([^|]+) \| ([^|]+) \|", VERSIONS, flags=re.M))
    for part, version in want.items():
        assert re.match(re.escape(version) + r"(,|$)", table[part]), f"{part}: development.md says {table[part]!r}, the files say {version!r}"
    assert f"Written for kind {kind_version}" in kind, "kind.yaml is for another version of kind"
    memory = found(r"^memory=(\d+)GB", setup)
    assert f"gives Linux {memory} GB of memory" in DEVELOPMENT, "development.md names another amount of memory"
    targets = set(re.findall(r"^([a-z-]+):", make, flags=re.M))
    told = "".join(f.read_text(encoding="utf-8") for f in (ROOT / "README.md", ROOT / "tests" / "README.md", *(ROOT / "docs").rglob("*.md")))
    unknown = set(re.findall(r"(?:`|^ *)make ([a-z-]+)", told, flags=re.M)) - targets
    assert not unknown, f"the Makefile has no {sorted(unknown)}"
    return f"{len(want)} versions, {len(targets)} commands"


@check("versions.lock names every version and image that the other files use")
def _():
    lock = {}
    for line in (ROOT / "versions.lock").read_text().splitlines():
        if line and not line.startswith("#"):
            kind, name, version, digest = line.split()
            assert (kind, name) not in lock, f"{name} is listed twice"
            assert digest == "-" or re.fullmatch(r"sha256:[0-9a-f]{64}", digest), f"{name}: {digest} is not a digest"
            lock[kind, name] = version, digest
    make, setup = (ROOT / "Makefile").read_text(), (ROOT / "setup.sh").read_text()
    for tool, version in re.findall(r"^(GO|KUBECTL|KIND|COSIGN)=(.+)", setup, flags=re.M):
        assert lock["tool", tool.lower()][0] == version, tool
    manifests = re.findall(r"= https://\S+?/v([\d.]+)/(?:manifests/)?(\S+\.yaml)", make)
    assert len(manifests) == sum(kind == "manifest" for kind, _ in lock), manifests
    for version, name in manifests:
        assert lock["manifest", name][0] == version and lock["manifest", name][1] != "-", name
    services = yaml.safe_load((LOCAL / "compose.yaml").read_text())["services"]
    nodes = yaml.safe_load((LOCAL / "kind.yaml").read_text())["nodes"]
    monitoring = yaml.safe_load((ROOT / "deploy" / "monitoring" / "compose.yaml").read_text())["services"]
    images = {s["image"] for s in (*services.values(), *monitoring.values())} | {n["image"] for n in nodes}
    for image in images:
        name, version, digest = re.fullmatch(r"(.+?):([^:@]+)@(sha256:\w+)", image).groups()
        assert lock["image", name] == (version, digest), f"{image} differs from versions.lock"
    for name, service in services.items():
        assert service["mem_limit"] == service["memswap_limit"], f"{name} has no memory limit, or may swap"
        assert all(p.startswith("127.0.0.1:") for p in service["ports"]), f"{name} is open to the network"
    for name, service in monitoring.items():
        assert service["mem_limit"] == service["memswap_limit"], f"{name} has no memory limit, or may swap"
        listens = [w for w in service.get("command", []) if "listen-address=" in w] or [service["environment"]["GF_SERVER_HTTP_ADDR"]]
        assert all(re.search(r"(^|=)127\.0\.0\.1(:|$)|listen-address=$", w) for w in listens), f"{name} is open to the network"
    assert sum(int(s["mem_limit"].removesuffix("m")) for s in monitoring.values()) <= 1024, "the monitoring may take more than 1 GB"
    for node in nodes:
        assert any(m["hostPath"].endswith("/registry-hosts.toml") for m in node["extraMounts"]), "a node cannot find the registry"
    for name in ("codeberg.org/forgejo/forgejo", "quay.io/keycloak/keycloak", "registry", "registry.k8s.io/metrics-server/metrics-server",
                 *(s["image"].split(":")[0] for s in monitoring.values())):
        assert re.sub(r"^v|-rootless$", "", lock["image", name][0]) in VERSIONS, f"development.md names another version of {name}"
    return f"{len(lock)} entries, {len(images)} images"


def anchor(heading):
    text = re.sub(r"[`*]|\[([^\]]*)\]\([^)]*\)", lambda m: m[1] or "", heading).strip().lower()
    return re.sub(r"[^\w\- ]", "", text).replace(" ", "-")


@check("every local link and anchor in the documents works")
def _():
    count = 0
    for doc in sorted([*ROOT.glob("*.md"), *ROOT.glob("docs/**/*.md"), *ROOT.glob("tests/*.md")]):
        text = re.sub(r"^(~~~|```).*?^\1", "", doc.read_text(encoding="utf-8"), flags=re.S | re.M)
        for target in re.findall(r"\]\(([^)\s]+)\)", text):
            if re.match(r"[a-z]+:", target):
                continue
            file, _, part = target.partition("#")
            path = (doc.parent / file) if file else doc
            assert path.exists(), f"{doc.name}: {target} does not exist"
            if part:
                body = re.sub(r"^(~~~|```).*?^\1", "", path.read_text(encoding="utf-8"), flags=re.S | re.M)
                anchors = {anchor(h) for h in re.findall(r"^#+ (.+)$", body, flags=re.M)}
                assert part in anchors, f"{doc.name}: no heading for {target}"
            count += 1
    return f"{count} links"


if __name__ == "__main__":
    for name, fn in CHECKS:
        try:
            detail = fn()
            results.append(True)
            print(f"pass  {name}" + (f"  ({detail})" if detail else ""))
        except Exception as exc:
            results.append(False)
            print(f"FAIL  {name}: {type(exc).__name__}: {exc}")
    print(f"{sum(results)} of {len(results)} checks passed")
    sys.exit(0 if all(results) else 1)
