"""What every part of the lab uses: processor time, memory and disk. The scripts of M5 let it run beside them.

    lab/venv/bin/python -B tests/m5/resources.py 60         # looks for a minute, and prints the table

Containers and Pods are read from their cgroups. The platform's six programs have no cgroup of their
own, so /proc tells about them. The memory of a cgroup is its working set, which is what the kernel
cannot simply take back.
"""
import json
import os
import pathlib
import re
import subprocess
import sys
import threading
import time

CGROUPS = pathlib.Path("/sys/fs/cgroup/system.slice")
TICK, PAGE = os.sysconf("SC_CLK_TCK"), os.sysconf("SC_PAGE_SIZE")
MB = 1024 * 1024
# Which part of the figure in the documents a name belongs to.
PARTS = (("platform's six processes", r"^process/"), ("Prometheus and Grafana", r"^sanad-monitoring-(prometheus|grafana)"), ("other monitoring", r"^sanad-monitoring-"),
         ("forge", r"^sanad-forge$"), ("database", r"^sanad-database$"), ("registry", r"^sanad-registry$"), ("Keycloak", r"^sanad-keycloak$"),
         ("application controller", r"^pod/platform-system/"), ("Argo CD", r"^pod/argocd/"), ("apps", r"^pod/(team-|native/)"), ("rest of Kubernetes", r"^(pod|node)/"))


def text(path):
    try:
        return pathlib.Path(path).read_text()
    except OSError:                                                 # it has just ended
        return ""


def cgroup(folder):
    """(seconds of processor time, bytes that it needs)"""
    cpu, memory, stat = text(folder / "cpu.stat"), text(folder / "memory.current"), text(folder / "memory.stat")
    if not (cpu and memory and stat):
        return None
    return int(re.search(r"usage_usec (\d+)", cpu)[1]) / 1e6, max(0, int(memory) - int(re.search(r"^inactive_file (\d+)", stat, re.M)[1]))


def process(pid):
    stat, memory = text(f"/proc/{pid}/stat").rpartition(")")[2].split(), re.search(r"^Pss:\s+(\d+)", text(f"/proc/{pid}/smaps_rollup"), re.M)
    return ((int(stat[11]) + int(stat[12]) + int(stat[13]) + int(stat[14])) / TICK, int(memory[1]) * 1024) if stat and memory else None


def containers():
    lines = subprocess.run(["docker", "ps", "--no-trunc", "--format", "{{.ID}} {{.Names}}"], capture_output=True, text=True).stdout.split("\n")
    return {name: CGROUPS / f"docker-{number}.scope" for number, name in (line.split() for line in lines if line) if name.startswith("sanad")}


def pods():
    out = subprocess.run(["kubectl", "--context", "kind-sanad", "get", "pods", "-A", "-o", "json"], capture_output=True, text=True).stdout
    return {p["metadata"]["uid"]: f"{p['metadata']['namespace']}/{p['metadata']['name']}" for p in json.loads(out or '{"items": []}')["items"]}


def programs():
    """The platform's own processes, and what they have started."""
    found = {}
    for folder in pathlib.Path("/proc").glob("[0-9]*"):
        words = text(folder / "cmdline").split("\0")
        if words[0].startswith("lab/bin/"):
            found[int(folder.name)] = words[0].rsplit("/", 1)[1]
    return found


class Watch:
    """Looks every few seconds. table gets (at, name, cpu, memory) with one line for each part."""

    def __init__(self, table, every=15):
        self.table, self.every, self.names, self.known, self.stopped = table, every, {}, 0, threading.Event()
        self.thread = threading.Thread(target=self.run, daemon=True)
        self.thread.start()

    def look(self):
        at = time.monotonic()
        if at - self.known > 60:                                    # new Pods and containers are few
            self.boxes, self.names, self.known = containers(), {**self.names, **pods()}, at
        for name, folder in self.boxes.items():
            inside = [f for f in folder.glob("kubelet.slice/kubelet-kubepods.slice/**/*-pod*.slice")] if "worker" in name or "control-plane" in name else []
            for one in inside:
                uid = re.search(r"-pod([0-9a-f_]+)\.slice", one.name)[1].replace("_", "-")
                if found := cgroup(one):
                    self.table.add(at=at, name=f"pod/{self.names.get(uid, 'unknown/' + uid)}", cpu=found[0], memory=found[1])
            if found := cgroup(folder):
                self.table.add(at=at, name=f"node/{name}" if inside else name, cpu=found[0], memory=found[1])
        for pid, name in programs().items():
            if found := process(pid):
                self.table.add(at=at, name=f"process/{name}/{pid}", cpu=found[0], memory=found[1])
        free = int(re.search(r"MemAvailable:\s+(\d+)", text("/proc/meminfo"))[1]) * 1024
        busy = [int(n) for n in text("/proc/stat").split("\n")[0].split()[1:9]]
        self.table.add(at=at, name="computer", cpu=(sum(busy) - busy[3] - busy[4]) / TICK, memory=free)

    def run(self):
        due = time.monotonic()
        while not self.stopped.wait(max(0, due - time.monotonic())):
            try:
                self.look()
            except Exception as error:
                print(f"resources: {error!r}", file=sys.stderr)
            due += self.every

    def stop(self):
        self.stopped.set()
        self.thread.join()


def summary(lines, since=0.0, before=float("inf")):
    """For each part: the average and the highest number of cores between two looks, and the average and the highest
    memory in MB. A node's cgroup holds all of its Pods, so the rest of Kubernetes is what is left without them."""
    series, rest = {}, PARTS[-1][0]
    for line in lines:
        if since <= float(line["at"]) < before:
            series.setdefault(line["name"], []).append((float(line["at"]), float(line["cpu"]), float(line["memory"])))
    cores, held = {}, {}
    for name, seen in series.items():
        part = next((part for part, pattern in PARTS if re.search(pattern, name)), "whole computer")
        for where, sign in ((part, 1), *([(rest, -1)] if name.startswith("pod/") and part != rest else [])):
            if name.startswith("pod/") and part == rest:            # its node counts it already
                continue
            for (t0, c0, _), (t1, c1, _) in zip(seen, seen[1:]):
                cores.setdefault(where, {}).setdefault(t1, 0)
                cores[where][t1] += sign * max(0, c1 - c0) / (t1 - t0)
            for at, _, memory in seen:
                held.setdefault(where, {}).setdefault(at, 0)
                held[where][at] += sign * memory
    out = {}
    for part in [part for part, _ in PARTS if part in cores] + ["whole computer"]:
        used, memory = list(cores.get(part, {}).values()), list(held.get(part, {}).values())
        if used:
            out[part] = {"cores": round(sum(used) / len(used), 3), "cores_highest": round(max(used), 3)}
            out[part] |= {"least_free_mb": round(min(memory) / MB)} if part == "whole computer" else {"memory_mb": round(sum(memory) / len(memory) / MB, 1), "memory_mb_highest": round(max(memory) / MB, 1)}
    return out


def disk(store=None):
    """Bytes in every volume, in the journal, in the archive of its log, and in the recovery store."""
    out = {}
    found = subprocess.run(["docker", "system", "df", "-v", "--format", "json"], capture_output=True, text=True).stdout
    size = lambda words: round(float(re.match(r"[\d.]+", words)[0]) * {"B": 1, "kB": 1e3, "MB": 1e6, "GB": 1e9}[re.sub(r"[\d.]+", "", words)])
    for volume in json.loads(found)["Volumes"]:
        if volume["Name"].startswith("sanad"):
            out[f"volume {volume['Name']}"] = size(volume["Size"])
    out["archive of the journal's log"] = sum(f.stat().st_size for f in pathlib.Path("lab/recovery/wal").glob("*") if f.is_file())
    if store and ":" in store:
        host, folder = store.split(":", 1)
        lines = subprocess.run(["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", host, f"cd {folder} && du -sk ledger.git mirrors images backups"], capture_output=True, text=True).stdout.splitlines()
        out |= {f"store {line.split()[1]}": int(line.split()[0]) * 1024 for line in lines}
    out["this computer's disk"] = os.statvfs("/").f_blocks * os.statvfs("/").f_frsize - os.statvfs("/").f_bavail * os.statvfs("/").f_frsize
    return out


if __name__ == "__main__":
    class List(list):
        def add(self, **values):
            self.append(values)
    rows = List()
    watch = Watch(rows, 5)
    time.sleep(float(sys.argv[1]) if sys.argv[1:] else 30)
    watch.stop()
    for part, found in summary(rows).items():
        print(f"{part:28} {found}")
    print(json.dumps(disk((pathlib.Path("lab/platform/store").read_text().strip())), indent=1))
