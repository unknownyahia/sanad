#!/usr/bin/env python3
"""Package 5.1: what the platform's programs are made of, and which known holes are in that.

    tests/m5/m5_01_scan.py       # or make scan. Needs the internet and `make services controller`, about five minutes

syft lists the parts of every program and of the controller's image. grype compares the lists with the
public databases, and govulncheck looks which holes the code can reach. docs/known-holes.md has the
decisions. A finding that is High or Critical, or that the code can reach, needs one there.
"""
import hashlib
import json
import os
import re
import tarfile
import urllib.request

from bench import code
from lib import ROOT, check, evidence, kubectl, lock, main, run

TOOLS, WORK = ROOT / "lab" / "tools", ROOT / "lab" / "m5" / "scan"
PAGE = ROOT / "docs" / "known-holes.md"
QUIET = {"SYFT_CHECK_FOR_APP_UPDATE": "false", "GRYPE_CHECK_FOR_APP_UPDATE": "false", "GRYPE_DB_CACHE_DIR": str(TOOLS / "grype-db"), "SYFT_REGISTRY_INSECURE_USE_HTTP": "true"}
IDS = re.compile(r"\b(?:GO-\d{4}-\d+|CVE-\d{4}-\d+|GHSA(?:-\w{4}){3})\b")


def scanner(name):
    """A scanner of the company Anchore, whose archive has the checksum in versions.lock."""
    version, digest = lock()["scanner", name]
    folder, archive = TOOLS / f"{name}-{version}", TOOLS / f"{name}-{version}.tar.gz"
    if not archive.exists():
        TOOLS.mkdir(parents=True, exist_ok=True)
        with urllib.request.urlopen(f"https://github.com/anchore/{name}/releases/download/v{version}/{name}_{version}_linux_amd64.tar.gz", timeout=120) as answer:
            archive.write_bytes(answer.read())
    assert "sha256:" + hashlib.sha256(archive.read_bytes()).hexdigest() == digest, f"{archive} has another checksum than versions.lock"
    with tarfile.open(archive) as content:
        content.extract(name, folder, filter="data")
    return folder / name


def decisions(text):
    """The table of the page: every number of a hole with the decision about it."""
    found = {}
    for line in text.splitlines():
        cells = [cell.strip() for cell in line.strip().strip("|").split("|")]
        if line.startswith("| ") and len(cells) == 5 and IDS.search(cells[0]):
            assert cells[3] and cells[4], f"no decision or no reason: {line}"
            found |= {number: cells[3] for number in IDS.findall(cells[0])}
    return found


def holes(source):
    """What grype knows about a list of parts: one entry for each hole, with all its numbers."""
    out = json.loads(run(LAB["grype"], source, "-q", "-o", "json", timeout=1200, **QUIET))
    LAB["database"] = out["descriptor"]["db"]["status"]["built"]
    found = {}
    for match in out["matches"]:
        hole, part = match["vulnerability"], match["artifact"]
        found[hole["id"]] = {"numbers": sorted({hole["id"], *(r["id"] for r in match.get("relatedVulnerabilities", []))}), "severity": hole["severity"],
                             "part": f"{part['name']} {part['version']}", "fixed in": hole["fix"]["versions"]}
    return found


def undecided(found, known):
    """The serious ones that the page does not mention, or that it calls fixed although they are still there."""
    out = {}
    for name, hole in found.items():
        said = [known[number] for number in hole["numbers"] if number in known]
        if hole["severity"] in ("High", "Critical") or hole.get("reached"):
            if not said or said[0].startswith("Fixed"):
                out[name] = hole
    return out


LAB = {}


@check("the scanners are the ones in versions.lock, and they find the holes of a part that is known to have some")
def _():
    LAB.update({name: scanner(name) for name in ("syft", "grype")})
    version, _ = lock()["scanner", "govulncheck"]
    run("go", "install", f"golang.org/x/vuln/cmd/govulncheck@v{version}", GOBIN=str(TOOLS / f"govulncheck-{version}"), GOFLAGS="")
    LAB["govulncheck"] = TOOLS / f"govulncheck-{version}" / "govulncheck"
    # A scan that finds nothing could be broken. This part was in the platform until 23 December 2026.
    old = holes("pkg:golang/golang.org/x/net@v0.57.0")
    known = decisions(PAGE.read_text())
    missing = {name for name, hole in old.items() if hole["severity"] in ("High", "Critical")} - known.keys()
    assert len(old) >= 9 and len(undecided(old, {})) >= 8, f"found only {sorted(old)}"
    assert not missing, f"docs/known-holes.md does not name {sorted(missing)}"
    return f"{len(old)} in golang.org/x/net 0.57.0. The database is of {LAB['database']}"


@check("every program, and the controller's image, has a list of its parts")
def _():
    global lists
    lists, folder = {}, evidence("parts")
    folder.mkdir(parents=True, exist_ok=True)
    run("rm", "-rf", WORK / "bin")
    (WORK / "bin").mkdir(parents=True)
    run("go", "build", "-p", "4", "-trimpath", "-o", f"{WORK}/bin/", "./cmd/...", timeout=1200)
    image = json.loads(kubectl("get", "deployment", "application-controller", "-n", "platform-system", "-o", "json"))["spec"]["template"]["spec"]["containers"][0]["image"]
    version = run("git", "rev-parse", "HEAD")
    for name, source in [(program.name, f"file:{program}") for program in sorted((WORK / "bin").iterdir())] + [("image-of-application-controller", f"registry:{image}")]:
        lists[name] = folder / f"{name}.spdx.json"
        run(LAB["syft"], "scan", source, "-q", "--source-name", name, "--source-version", version, "-o", f"spdx-json={lists[name]}", **QUIET)
    parts = {name: {(p["name"], p.get("versionInfo")) for p in json.loads(file.read_text())["packages"]} for name, file in lists.items()}
    for name, found in parts.items():
        assert {"sanad.internal", "stdlib"} <= {part for part, _ in found} and len(found) > 2, f"{name} has only {found}"
    missing = {part for part, _ in parts["application-controller"]} - {part for part, _ in parts["image-of-application-controller"]} - {"application-controller"}
    assert not missing, f"the image lacks {missing}"
    everything = {part for found in parts.values() for part, _ in found} - {*lists}
    return f"{len(lists)} lists with {len(everything)} different parts, for the code {code('HEAD')[:12]}"


@check("every serious finding has a decision")
def _():
    found = {}
    for name, file in lists.items():
        for number, hole in holes(f"sbom:{file}").items():
            found.setdefault(number, {**hole, "programs": []})["programs"].append(name)
    evidence("grype.json").write_text(json.dumps(found, indent=1) + "\n")
    # govulncheck ends with 3 if it has found something. Each finding goes from the hole to our own code, if there is a way.
    out = run(LAB["govulncheck"], "-format", "json", "./...", ok=False, timeout=1200)
    assert out.returncode in (0, 3) and '"config"' in out.stdout, out.stderr
    evidence("govulncheck.json").write_text(out.stdout)
    reached, text, decoder = {}, out.stdout.strip(), json.JSONDecoder()
    while text:
        message, end = decoder.raw_decode(text)
        text = text[end:].lstrip()
        if finding := message.get("finding"):
            step = finding["trace"][0]
            reached[finding["osv"]] = reached.get(finding["osv"], False) or "function" in step
            found.setdefault(finding["osv"], {"numbers": [finding["osv"]], "severity": "Unknown", "part": f"{step['module']} {step.get('version')}", "fixed in": [finding.get("fixed_version")], "programs": []})
    for number, way in reached.items():
        found[number]["reached"] = way
    left = undecided(found, decisions(PAGE.read_text()))
    evidence("findings.json").write_text(json.dumps(found, indent=1) + "\n")
    assert not left, f"docs/known-holes.md has to say what happens with {json.dumps(left)}"
    return f"{len(found)} findings, {len([1 for hole in found.values() if hole['severity'] in ('High', 'Critical')])} of them serious, and {sum(reached.values())} that the code can reach"


if __name__ == "__main__":
    os.chdir(ROOT)
    main()
