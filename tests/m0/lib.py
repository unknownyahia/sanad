"""What the M0 checks share: the list of checks, commands, and the lab's addresses.

Every script prints one line for each check and ends with "N of M checks passed", like
the contract tests. scripts/evidence.py keeps that output. Extra raw files go into
EVIDENCE_DIR, or into a new folder in lab/m0/trials when a script runs without the recorder.
"""
import json
import os
import pathlib
import re
import signal
import subprocess
import sys
import time
import traceback

ROOT = pathlib.Path(__file__).resolve().parent.parent.parent
EVIDENCE = pathlib.Path(os.environ.get("EVIDENCE_DIR") or ROOT / "lab" / "m0" / "trials" / time.strftime("%m%d-%H%M%S"))
CONTEXT = "kind-sanad"
CHECKS, results = [], []
sys.path.insert(0, str(ROOT / "contracts" / "tests"))
sys.path.append(str(ROOT / "scripts"))


def check(name):
    def wrap(fn):
        CHECKS.append((name, fn))
        return fn
    return wrap


def evidence(name):
    EVIDENCE.mkdir(parents=True, exist_ok=True)
    return EVIDENCE / name


def run(*cmd, stdin=None, ok=True, timeout=600, **env):
    out = subprocess.run([str(c) for c in cmd], input=stdin, capture_output=True, text=True, timeout=timeout,
                         cwd=ROOT, env={**os.environ, **env})
    if ok and out.returncode:
        raise RuntimeError(f"{' '.join(str(c) for c in cmd)[:120]}: {(out.stderr or out.stdout).strip()[-600:]}")
    return out.stdout.strip() if ok else out


def kubectl(*args, **more):
    return run("kubectl", "--context", CONTEXT, *args, **more)


def objects(*args):
    return json.loads(kubectl("get", *args, "-o", "json"))["items"]


def until(fn, what, timeout=120, pause=1):
    """Waits for fn() to return a true value without raising."""
    end, last = time.monotonic() + timeout, None
    while time.monotonic() < end:
        try:
            last = fn()
            if last:
                return last
        except Exception as exc:
            last = exc
        time.sleep(pause)
    raise AssertionError(f"timed out after {timeout} s waiting for {what}: {str(last)[:300]}")


def lock():
    """versions.lock as {(kind, name): (version, digest)}."""
    rows = [line.split() for line in (ROOT / "versions.lock").read_text().splitlines() if line and not line.startswith("#")]
    return {(kind, name): (version, digest) for kind, name, version, digest in rows}


def secret(name):
    return (ROOT / "lab" / "secrets" / name).read_text().strip()


def available_mb():
    return int(re.search(r"MemAvailable:\s+(\d+)", pathlib.Path("/proc/meminfo").read_text())[1]) // 1024


def main(stop_at_failure=False):
    """Runs the checks in order. It stops if the first one fails, because that is the setup,
    and with stop_at_failure after any failure."""
    if sys.argv[1:]:
        sys.exit(sys.modules["__main__"].__doc__)
    signal.signal(signal.SIGTERM, lambda *_: sys.exit("stopped"))       # so that the clean-up at the end still runs
    started = time.monotonic()           # the wall clock of WSL can jump backwards
    for name, fn in CHECKS:
        try:
            detail = fn()
            results.append(True)
            print(f"pass  {name}" + (f"  ({detail})" if detail else ""), flush=True)
        except Exception as exc:
            results.append(False)
            print(f"FAIL  {name}: {type(exc).__name__}: {exc}", flush=True)
            if not isinstance(exc, AssertionError):
                traceback.print_exc()
            if stop_at_failure or len(results) == 1:
                break
    left = len(CHECKS) - len(results)
    print(f"{sum(results)} of {len(CHECKS)} checks passed in {time.monotonic() - started:.0f} s" + (f", {left} not run" if left else ""))
    sys.exit(0 if len(results) == len(CHECKS) and all(results) else 1)
