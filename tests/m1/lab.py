"""What the M1 checks share: a tenant with real Pods of the test service, and the two
replicas of the deployed application controller.

The scripts play Argo CD and the merge service, with the accounts of those two. Everything
between an approved spec and an answering app is done by the controller and by Kubernetes.
"""
import atexit
import json
import pathlib
import subprocess
import sys
import threading
import time
import uuid

sys.path.insert(1, str(pathlib.Path(__file__).resolve().parents[1] / "m0"))

import lib                                                          # noqa: E402
import signing                                                      # noqa: E402
from lib import CONTEXT, ROOT, evidence, kubectl, lock, objects, run, secret  # noqa: E402
import reference as ref                                             # noqa: E402
import test_kubernetes as k8s                                       # noqa: E402

k8s.CONTEXT = CONTEXT
CONTROLLER = ("-n", "platform-system", "-l", "app.kubernetes.io/name=application-controller")


def until(fn, what, timeout=120, pause=0.2):
    return lib.until(fn, what, timeout, pause)


class Follow:
    """A command that prints until it is stopped, at the latest when the script ends."""

    def __init__(self, line, *command):
        self.line, self.command, self.stopped, self.lock = line, command, False, threading.Lock()
        self.begin()
        self.thread = threading.Thread(target=self.read, daemon=True)
        self.thread.start()
        atexit.register(self.end, subprocess.Popen.kill)

    def begin(self):
        self.process = subprocess.Popen(["kubectl", "--context", CONTEXT, *self.command], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)

    def read(self):
        for text in self.process.stdout:
            self.line(text.strip())

    def end(self, how):
        with self.lock:                             # nothing begins again after this
            self.stopped = True
            how(self.process)

    def stop(self):
        self.end(subprocess.Popen.terminate)
        self.thread.join()


def pushed(name):
    run("docker", "push", "-q", name)
    return name.rsplit(":", 1)[0] + "@" + run("docker", "buildx", "imagetools", "inspect", name, "--format", "{{.Manifest.Digest}}")


def images():
    """The two versions of the test service, and a client that can send requests."""
    run("make", "fixture")
    version, digest = lock()["image", "busybox"]
    run("docker", "pull", "-q", f"busybox:{version}@{digest}")
    run("docker", "tag", f"busybox@{digest}", f"localhost:5001/approved/client:{version}")
    return {"a": pushed("localhost:5001/approved/fixture:a"), "b": pushed("localhost:5001/approved/fixture:b"),
            "client": pushed(f"localhost:5001/approved/client:{version}")}


def sign(reference):
    """Signs an image with the release key of the lab and checks the signature as the merge service does. M0-09 made the key."""
    words = ("cosign", "verify", "--key", signing.KEYS / "release.pub", "--rekor-threshold=0", reference)
    if run(*words, ok=False).returncode:
        signing.sign(reference)
    found = json.loads(run(*words))
    assert found[0]["critical"]["image"]["docker-manifest-digest"] == reference.split("@")[1], found
    return "signature verified"


def decide(value, *references):
    """What the merge service writes into the list after a signature check."""
    k8s.kubectl("patch", "configmap", "image-decisions", "-n", "platform-system", "--type=merge", "-p",
                json.dumps({"data": {r.split("@sha256:")[1]: value for r in references}}), user=k8s.MERGE)


class App:
    """One app of one tenant, from its first release to its last."""

    def __init__(self, space, name="web"):
        self.space, self.name, self.life = space, name, f"lc-{uuid.uuid4()}"
        self.releases = []

    def release(self, image, fixture="a-first", **config):
        """Approves and syncs the next release, and returns its spec."""
        spec = json.loads(json.dumps(ref.load(fixture)["spec"]))
        spec["lifecycle"]["id"], spec["release"]["id"], spec["image"] = self.life, f"rel-{uuid.uuid4()}", image
        spec["config"] = {"nonSecret": dict(sorted(config.items())), "secretRefs": []}
        self.sync(spec)
        self.releases.append(spec["release"]["id"])
        return spec

    def register(self, decision):
        k8s.register(self.life, f"{self.name}:{decision}", self.space)

    def sync(self, spec):
        self.spec = spec
        app = {"apiVersion": f"{ref.GROUP}/v1alpha1", "kind": "Application", "metadata": {"name": self.name, "namespace": self.space}, "spec": spec}
        return until(lambda: k8s.sync(app), "admission to accept the spec", 60)

    def live(self):
        return k8s.get(k8s.APPS, self.name, self.space)

    def condition(self, name):
        """A condition, if it is about the spec that is in the cluster now."""
        live = self.live()
        for c in live.get("status", {}).get("conditions", []):
            if c["type"] == name and c["observedGeneration"] == live["metadata"]["generation"]:
                return c
        return {"type": name, "status": "Unknown", "reason": "", "message": "nobody has looked at this spec yet"}

    def ready(self):
        c = self.condition("Ready")
        assert c["status"] == "True", c["message"]
        return True

    def pods(self):
        found = objects("pods", "-n", self.space, "-l", f"{ref.GROUP}/app={self.name}")
        return [p for p in found if not p["metadata"].get("deletionTimestamp")]

    def versions(self):
        """The app and its resources, each with the number that the server counts up with every change."""
        kinds = "applications.sanad.internal,deployment,service,poddisruptionbudget,horizontalpodautoscaler"
        found = json.loads(kubectl("get", kinds, "-n", self.space, "-o", "json"))["items"]
        return {o["kind"]: o["metadata"]["resourceVersion"] for o in found if o["metadata"]["name"] == self.name}


    def settled(self):
        """Waits until no old Pod is left and nothing has changed for three seconds. Returns the versions."""
        gate = f"{ref.GROUP}/app={self.name}"
        until(lambda: not [p for p in objects("pods", "-n", self.space, "-l", gate) if p["metadata"].get("deletionTimestamp")], "the old Pods to stop", 60)

        def quiet():
            before = self.versions()
            time.sleep(3)
            return before == self.versions() and before
        return until(quiet, "the app to come to rest", 60)


def tenant(space):
    kubectl("delete", "namespace", space, "--ignore-not-found", "--timeout=180s")
    k8s.install(space)


class Changes(Follow):
    """Keeps every value that something in the cluster takes, in order.

    The API server closes every watch after 30 to 60 minutes, and kubectl then ends as if nothing had happened. So the
    next one begins, with the value of that moment. What came and went in between is missing, and cut says when that was."""

    def __init__(self, *what, path):
        self.seen, self.cut = [], []                # each value is (seconds, value), and each cut is a time
        super().__init__(self.note, "get", *what, "--watch", "-o", "jsonpath=" + path + r'{"\n"}')

    def read(self):
        while True:
            began = time.monotonic()
            super().read()
            with self.lock:
                if self.stopped:
                    return
                if self.seen:                       # before the first value, there was nothing to miss
                    self.cut.append(time.monotonic())
            if time.monotonic() - began < 2:        # it is not there yet, or nobody answers
                time.sleep(0.2)
            with self.lock:
                if self.stopped:
                    return
                self.begin()

    def note(self, value):
        if not self.seen or self.seen[-1][1] != value:
            self.seen.append((time.monotonic(), value))

    def since(self, moment):
        """The values after this moment, without the one that was there already. Fails if one can be missing."""
        cut = [t for t in self.cut if t > moment]
        assert not cut, f"the watch has ended by itself {len(cut)} times since then, so a value can be missing"
        return [value for t, value in self.seen if t > moment]


class Requests(Follow):
    """Asks an app five times a second through its Service, from a Pod of the same tenant."""

    def __init__(self, app, client):
        self.answers = []                           # each one is (seconds, version of the app, or None without an answer)
        pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "client", "namespace": app.space}, "spec": {
            "automountServiceAccountToken": False, "terminationGracePeriodSeconds": 0,
            "securityContext": {"runAsNonRoot": True, "runAsUser": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
            "containers": [{"name": "client", "image": client, "command": ["sleep", "86400"],
                            "resources": {"requests": {"cpu": "50m", "memory": "32Mi"}, "limits": {"cpu": "200m", "memory": "64Mi"}},
                            "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}}}]}}
        until(lambda: kubectl("apply", "-f", "-", stdin=json.dumps(pod)), "admission to know the client's image", 60)
        kubectl("wait", "--for=condition=Ready", "pod/client", "-n", app.space, "--timeout=120s")
        super().__init__(lambda line: self.answers.append((time.monotonic(), json.loads(line)["version"] if line else None)),
                         "exec", "-n", app.space, "client", "--", "sh", "-c",
                         f"while :; do wget -q -T 2 -O - http://{app.name}/ || echo; sleep 0.2; done")

    def since(self, moment=0):
        """How many answers each version has given since then. None counts the requests without an answer."""
        found = [v for t, v in self.answers if t >= moment]
        return {v: found.count(v) for v in dict.fromkeys(found)}

    def gaps(self, moment=0):
        """The requests without an answer, in seconds since that moment."""
        return [round(t - moment, 1) for t, v in self.answers if t >= moment and v is None]


# --- the controller ----------------------------------------------------------
def replicas():
    return {p["metadata"]["name"]: p["spec"]["nodeName"] for p in objects("pods", *CONTROLLER) if k8s.is_ready(p)}


def leader():
    """The Pod whose process holds the lease."""
    holder = kubectl("get", "lease", "application-controller", "-n", "platform-system", "-o", "jsonpath={.spec.holderIdentity}")
    return holder.split("_")[0]


def two_replicas():
    found = replicas()
    assert len(found) == 2 and len(set(found.values())) == 2 and leader() in found, (found, leader())
    return found


def node_of(pod):
    return kubectl("get", "pod", pod, "-n", "platform-system", "-o", "jsonpath={.spec.nodeName}")


def signal(node, name):
    """Sends a signal to the controller's process on a node. Each node runs one replica at most."""
    run("docker", "exec", node, "pkill", f"-{name}", "-f", "^/application-controller")


def take_down(node, seconds=20):
    """Kills the controller's process on a node, and again whenever the kubelet has started it.

    The kubelet brings a killed process back within a second. Without the repetition it could
    get its own lease again, and the other replica would have nothing to take over."""
    subprocess.Popen(["docker", "exec", node, "sh", "-c",
                      f"end=$(($(date +%s) + {seconds})); while [ $(date +%s) -lt $end ]; do pkill -KILL -f ^/application-controller; sleep 0.05; done"])
    until(lambda: not run("docker", "exec", node, "pgrep", "-f", "^/application-controller", ok=False).stdout.strip(), "the process to be gone", 5, 0.02)


def leaders():
    """Every holder of the lease from now on. An empty name means that the lease was given back."""
    return Changes("lease", "application-controller", "-n", "platform-system", path="{.spec.holderIdentity}")


def keep_log(name):
    """Keeps what both replicas have logged, also before a restart of their process."""
    text = ""
    for pod in objects("pods", *CONTROLLER):
        for before in (["--previous"], []):
            out = run("kubectl", "--context", CONTEXT, "logs", "-n", "platform-system", pod["metadata"]["name"], *before, ok=False)
            text += f"--- {pod['metadata']['name']} on {pod['spec']['nodeName']}{' before its restart' if before else ''}\n{out.stdout}"
    evidence(name).write_text(text)
