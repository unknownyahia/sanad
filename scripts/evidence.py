#!/usr/bin/env python3
"""Runs one command and keeps its raw output.

    scripts/evidence.py M0-02 --expected "every check passes" -- make check-cluster
    scripts/evidence.py 1.2 --expected "every test passes" -- make check-controller
    scripts/evidence.py M1-checkpoint --expected "every check passes" -- tests/m1/checkpoint.py

Creates evidence/m0/M0-02/<UTC time>/ for a check of M0, or evidence/m1/1.2/<UTC time>/ for
a work package, with run.json, output.txt, memory.tsv and SHA256SUMS. It exits with the
command's own exit code. The command finds the folder in the variable EVIDENCE_DIR and can
leave more raw files there.

The folder exists before the command starts, so an interrupted run leaves its trace too.
Uncommitted changes are refused, because run.json names the commit that was tested.
Whatever is stored in lab/secrets is replaced before the checksums are made.
"""
import argparse
import datetime
import hashlib
import json
import os
import pathlib
import re
import signal
import subprocess
import sys
import threading
import time

ROOT = pathlib.Path(__file__).resolve().parent.parent
SECRETS = ROOT / "lab" / "secrets"


def text_of(*cmd):
    return subprocess.run(cmd, capture_output=True, text=True, cwd=ROOT).stdout.rstrip()


def utc():
    return datetime.datetime.now(datetime.timezone.utc)


def meminfo():
    return {k: int(v) // 1024 for k, v in re.findall(r"^(\w+):\s+(\d+)", pathlib.Path("/proc/meminfo").read_text(), flags=re.M)}


def environment():
    cpu = re.search(r"model name\s*: (.+)", pathlib.Path("/proc/cpuinfo").read_text())[1]
    lock = ROOT / "versions.lock"
    return {"computer": f"{cpu}, {os.cpu_count()} threads", "kernel": os.uname().release,
            "memory_mb": meminfo()["MemTotal"],
            "versions_lock_sha256": hashlib.sha256(lock.read_bytes()).hexdigest() if lock.exists() else None}


def secret_values():
    """Every value in lab/secrets that is long enough to be one, longest first."""
    found = {}
    for file in sorted(SECRETS.rglob("*")) if SECRETS.exists() else []:
        if not file.is_file() or file.suffix == ".pub":
            continue
        for line in file.read_text(errors="ignore").splitlines():
            value = re.sub(r"^[A-Z_]+=", "", line.strip())
            if len(value) >= 12 and not value.startswith("-----"):
                found[value] = file.name
    return sorted(found.items(), key=lambda item: -len(item[0]))


def redact(folder):
    """Returns how many files held a secret."""
    values, touched = secret_values(), 0
    for file in folder.rglob("*"):
        if file.is_file():
            data = clean = file.read_bytes()
            for value, name in values:
                clean = clean.replace(value.encode(), f"[secret {name}]".encode())
            if clean != data:
                file.write_bytes(clean)
                touched += 1
    return touched


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("check", help="a check like M0-02, a work package like 1.2, or M1-checkpoint")
    p.add_argument("--expected", required=True)
    p.add_argument("--show", help="the command to write down, when the real one holds a password")
    p.add_argument("--purpose", choices=("trial", "campaign"), default="trial", help="of a run of M5. Only the campaign counts")
    words = sys.argv[1:]
    cut = words.index("--") if "--" in words else len(words)
    args, command = p.parse_args(words[:cut]), words[cut + 1:]
    if not command:
        p.error("write the command after --")
    milestone = re.fullmatch(r"M(\d)-(?:\d\d|checkpoint)|(\d)\.\d", args.check)
    if not milestone:
        p.error(f"{args.check} is neither a check like M0-02, nor a work package like 1.2, nor M1-checkpoint")
    milestone = "m" + (milestone[1] or milestone[2])
    dirty = [line for line in text_of("git", "status", "--porcelain").splitlines()
             if not re.match(r".. evidence/", line)]
    if dirty:
        sys.exit("Commit these changes first, so that the evidence names what was tested:\n" + "\n".join(dirty))

    while True:                             # runs that start together get folders one second apart
        started = utc()
        folder = ROOT / "evidence" / milestone / args.check / started.strftime("%Y-%m-%dT%H-%M-%SZ")
        try:
            folder.mkdir(parents=True)
            break
        except FileExistsError:
            time.sleep(1)
    run = {"check": args.check, **({"purpose": args.purpose} if milestone == "m5" else {}), "commit": text_of("git", "rev-parse", "HEAD"), "started_at": started.strftime("%FT%TZ"),
           "finished_at": None, "environment": environment(), "command": args.show or " ".join(command), "exit_code": None,
           "expected": args.expected, "observed": "interrupted before it finished", "skipped": [], "result": "failed",
           "decided_by": "the exit code"}
    report = folder / "run.json"
    report.write_text(json.dumps(run, indent=2) + "\n")

    done, lowest = threading.Event(), [meminfo()["MemAvailable"]]

    def watch_memory():
        with open(folder / "memory.tsv", "w") as out:
            out.write("time\tavailable_mb\tswap_used_mb\n")
            while True:
                m = meminfo()
                lowest[0] = min(lowest[0], m["MemAvailable"])
                out.write(f"{utc():%FT%TZ}\t{m['MemAvailable']}\t{m['SwapTotal'] - m['SwapFree']}\n")
                out.flush()
                if done.wait(5):
                    return
    watcher = threading.Thread(target=watch_memory)
    watcher.start()

    child = subprocess.Popen(command, cwd=ROOT, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                             env={**os.environ, "EVIDENCE_DIR": str(folder), "PYTHONUNBUFFERED": "1"})
    signal.signal(signal.SIGTERM, lambda *_: child.terminate())
    lines = []
    with open(folder / "output.txt", "wb") as out:
        for line in child.stdout:
            out.write(line)
            out.flush()
            sys.stdout.buffer.write(line)
            sys.stdout.flush()
            lines.append(line.decode(errors="replace").rstrip())
    code = child.wait()
    done.set()
    watcher.join()

    run.update(finished_at=utc().strftime("%FT%TZ"), exit_code=code, result="failed" if code else "passed",
               observed=next((line for line in reversed(lines) if line.strip()), "no output"),
               skipped=[line for line in lines if re.match(r"skip\s", line)], lowest_available_memory_mb=lowest[0])
    report.write_text(json.dumps(run, indent=2) + "\n")
    run["files_with_secrets_removed"] = redact(folder)
    text = json.loads(report.read_text())
    text["files_with_secrets_removed"] = run["files_with_secrets_removed"]
    report.write_text(json.dumps(text, indent=2) + "\n")
    files = sorted(f for f in folder.rglob("*") if f.is_file())
    (folder / "SHA256SUMS").write_text("".join(
        f"{hashlib.sha256(f.read_bytes()).hexdigest()}  {f.relative_to(folder)}\n" for f in files))
    print(f"{run['result']}: {folder.relative_to(ROOT)}")
    sys.exit(code if code >= 0 else 128 - code)


if __name__ == "__main__":
    main()
