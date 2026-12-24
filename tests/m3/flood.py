"""Sends requests to the platform API as fast as it can: a helper of m3_05_isolation.py.

It is a process of its own, so it does not slow down what is measured there. The first line of
its input says what to send, and it stops when the input ends. Then it prints what came back.
"""
import http.client
import json
import pathlib
import sys
import threading
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[2] / "contracts" / "tests"))
from test_schema import uuid7                                       # noqa: E402

plan = json.loads(sys.stdin.readline())             # address, tenant, epoch, spec, and the tokens of a reader and of a developer
going, lock, number = True, threading.Lock(), 0
counts, waits, slowest = {}, set(), 0


def send(token, method, path, body=None, **headers):
    line = http.client.HTTPConnection(plan["address"], timeout=30)
    try:
        line.request(method, path, json.dumps(body) if body else None,
                     {"Authorization": f"Bearer {token}", "Content-Type": "application/json", **{k.replace("_", "-"): v for k, v in headers.items()}})
        found = line.getresponse()
        found.read()
        return found.status, found.headers["Retry-After"]
    finally:
        line.close()


def work(person):
    global number, slowest
    apps = f"/v1/tenants/{plan['tenant']}/applications"
    while going:
        with lock:
            number += 1
            n = number
        asks = person == "developer" and n % 4 == 0
        began = time.monotonic()
        try:
            if asks:
                status, wait = send(plan[person], "POST", apps, {"name": f"flood-{n}", "spec": plan["spec"]}, Recovery_Epoch=plan["epoch"], Idempotency_Key=str(uuid7()))
            else:
                status, wait = send(plan[person], "GET", (apps, apps + "/web/releases", apps.replace("applications", "operations"))[n % 3])
        except OSError as exc:
            status, wait = type(exc).__name__, None
        with lock:
            key = f"{'ask for an app' if asks else 'read'}: {status}"
            counts[key] = counts.get(key, 0) + 1
            slowest = max(slowest, time.monotonic() - began)
            if status == 429:
                waits.add(wait)


threads = [threading.Thread(target=work, args=(person,), daemon=True) for person in ("reader", "developer") for _ in range(6)]
[t.start() for t in threads]
sys.stdin.read()
going = False
[t.join(60) for t in threads]
print(json.dumps({"answers": dict(sorted(counts.items())), "Retry-After": sorted(waits, key=str), "slowest in s": round(slowest, 2)}))
