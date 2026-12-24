#!/usr/bin/env python3
"""Writes what the Python reference answers for inputs that Go must repeat.

    lab/venv/bin/python internal/application/testdata/generate.py           # write the files
    lab/venv/bin/python internal/application/testdata/generate.py --check   # fail if one is old

reference.json has requests with their normal form, fingerprint and resources. readiness.json
has the evidence for a Ready release, and what is still missing after some of it was changed.
"""
import itertools
import json
import pathlib
import random
import sys

HERE = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parents[2] / "contracts" / "tests"))
import check_contracts as contracts                                 # noqa: E402
import reference as ref                                             # noqa: E402

CPU = ["100m", "0.1", "1", "1.5", "0.29", "2", "1000m", "0.001", "00.5", "250m", "0.0001", "0", "-1", "1M", "", "m", "1e3", "1.", ".5", "100 m", "0.5m"]
MEMORY = ["128Mi", "0.25Gi", "1Gi", "262144Ki", "134217728", "1024Mi", "0.5Gi", "1.5Gi", "100M", "1G", "1Ti", "1Xi", "0Mi", "1.0Mi", "0.1Mi", "2000k", "1024k"]
# What JSON, HTML and RFC 8785 treat in their own ways: quotes, <>&, line breaks, other control characters, and text outside ASCII.
TEXTS = ["", "info", " a b ", 'say "hi"', "it's", "a\\b", "a/b", "<a href='x'>&amp;</a>", "line\nbreak\r\n\ttab", "\x00\x01\x08\x0c\x1f\x7f",
         "caf\u00e9", "\u0633\u0646\u062f", "\u2028\u2029", "\U0001f600", "\ufeff", "null", "true", "1", "1.0", "$(LOG_LEVEL)", "${HOME}", "x" * 200]
NAMES = ["LOG_LEVEL", "A", "B", "A_B", "AB", "A1", "Z", "FIXTURE_READY", "DB_PASSWORD", "ZZ_9"]


def spec(chance):
    """A request with a random choice of fields. Most are valid, and some are not."""
    pick, some = chance.choice, lambda share: chance.random() < share

    def amounts():
        good = some(0.93)
        return {"cpu": pick(CPU[:10] if good else CPU), "memory": pick(MEMORY[:8] if good else MEMORY)}
    out = {"image": f"localhost:5001/approved/{pick(['demo', 'a/b.c', 'x_y'])}@sha256:" + pick("0123456789abcdef") * 64, "port": pick([1024, 8080, 65535]),
           "resources": {"requests": amounts(), "limits": amounts()}}
    if some(0.8):
        numbers = {"replicas": pick([1, 2, 3, 20])} if some(0.5) else {"mode": "auto", "minReplicas": pick([1, 2]), "maxReplicas": pick([2, 5])}
        if some(0.1):
            numbers.pop(pick(list(numbers)))
        if some(0.4) and "minReplicas" in numbers or some(0.05):
            numbers["targetCPUUtilization"] = pick([10, 50, 90])
        if "minReplicas" not in numbers and some(0.5):
            numbers["mode"] = pick(["fixed", "fixed", "auto"])
        out["scaling"] = numbers
    if some(0.5):
        out["health"] = {k: pick(["/", "/ready", "/a~b/c.d-e_f"]) for k in ("readinessPath", "livenessPath", "startupPath") if some(0.6)}
    if some(0.4):
        out["disruption"] = {"minAvailable": pick([0, 1, 2])} if some(0.8) else {}
    if some(0.8):
        out["config"] = {}
        if some(0.9):
            out["config"]["nonSecret"] = {n: pick(TEXTS) for n in chance.sample(NAMES, chance.randint(0, 5))}
        if some(0.6):
            out["config"]["secretRefs"] = [{"env": n, "secret": pick(["db", "a-b"]), "key": pick(["password", "tls.crt"])}
                                           for n in chance.sample(NAMES, chance.randint(0, 4))]
    if some(0.3):
        out["exposure"] = "internal"
    return out


def answer(n, given):
    try:
        normal = ref.normalize(given)
    except ref.InvalidSpec as refused:
        return {"input": given, "refused": str(refused)}
    app = {"metadata": {"name": f"app-{n}", "namespace": f"team-{n % 7}", "uid": f"uid-{n}"},
           "spec": {"lifecycle": {"id": f"lc-{n}", "state": "Active"}, "release": {"id": f"rel-{n}", "strategy": "rolling"}, **normal}}
    children = ref.render(app)
    return {"input": given, "app": app, "fingerprint": ref.fingerprint(app["spec"]), "childrenFingerprint": ref.rendered_fingerprint(children),
            "kinds": [c["kind"] for c in children]}


def lines(all_of_them):
    return "[\n" + ",\n".join(json.dumps(c, sort_keys=True, separators=(",", ":")) for c in all_of_them) + "\n]\n"


def requests():
    chance = random.Random(2026)
    cases = [answer(n, spec(chance)) for n in range(300)]
    return lines(cases), f"{len(cases)} requests, {sum('refused' in c for c in cases)} of them refused"


def readiness():
    """Every gap alone, and every two together. Two of them show which one is reported first."""
    healthy = {name: contracts.serving(name) for name in ("a-first", "auto-scaling")}
    cases = [{"what": name, "fixture": name, "changes": []} for name in healthy]
    gaps = [{"what": what, "fixture": fixture, "changes": changes} for what, (fixture, _, changes) in contracts.GAPS.items()]
    pairs = [{"what": f"{a['what']}, and {b['what']}", "fixture": a["fixture"], "changes": a["changes"] + b["changes"]}
             for a, b in itertools.combinations(gaps, 2) if a["fixture"] == b["fixture"] and not overlap(a, b)]
    for case in cases + gaps + pairs:
        case["state"], case["missing"] = contracts.judge(contracts.put(healthy[case["fixture"]], case["changes"]))
    text = '{"healthy":' + json.dumps(healthy, sort_keys=True, separators=(",", ":")) + ',\n"cases":' + lines(cases + gaps + pairs) + "}\n"
    return text, f"{len(gaps)} gaps, {len(pairs)} pairs of them"


def overlap(a, b):
    """Tells whether one change replaces something that the other one looks into."""
    return any(tuple(p[:n]) == tuple(q[:n]) for p, _ in a["changes"] for q, _ in b["changes"] for n in [min(len(p), len(q))])


if __name__ == "__main__":
    if sys.argv[1:] not in ([], ["--check"]):
        sys.exit(__doc__)
    for name, (text, what) in {"reference.json": requests(), "readiness.json": readiness()}.items():
        file = HERE / name
        if sys.argv[1:]:
            if not file.exists() or file.read_text() != text:
                sys.exit(f"{name} is old. Run generate.py.")
            print(f"pass  {name} is what the Python reference answers  ({what})")
        else:
            file.write_text(text)
            print(f"{name}: written, {len(text) // 1024} KB, {what}")
