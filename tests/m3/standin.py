#!/usr/bin/env python3
"""A computer in a container that stands in for the one with the recovery store: the real sshd, an
account with a home folder and a shell, and Git. A test of the store can be tried on it first.

    lab/venv/bin/python -B tests/m3/standin.py COMMAND...

The computer gets a small store with the same names as the real one, both restricted keys, and the
operator's own key. All three are new. COMMAND finds the store in TEST_STORE, the two logins in
TEST_LOGINS, and an ssh in PATH that knows the operator's key. The container has no port on this
computer's own addresses, and it goes away at the end.
"""
import atexit
import contextlib
import json
import os
import pathlib
import subprocess
import sys
import time

ROOT = pathlib.Path(__file__).resolve().parents[2]
IMAGE, ACCOUNT, STORE = "sanad-test-computer", "sanad", "sanad-recovery/lab"
# The forge's image is here anyway, and has everything but sshd. An account without a password is
# locked for sshd, and one with an impossible password is not.
RECIPE = """FROM {base}
USER root
RUN apk add -q --no-cache openssh-server && ssh-keygen -A -q && adduser -D -s /bin/sh sanad && echo 'sanad:*' | chpasswd -e 2>/dev/null
ENTRYPOINT ["/usr/sbin/sshd", "-D", "-e", "-o", "PasswordAuthentication=no", "-o", "AllowTcpForwarding=yes", "-o", "X11Forwarding=yes"]
"""


def run(*words, stdin=None, **env):
    out = subprocess.run([str(w) for w in words], input=stdin, capture_output=True, text=True, env={**os.environ, **env}, timeout=600)
    if out.returncode:
        raise RuntimeError(f"{' '.join(map(str, words))[:100]}: {out.stderr.strip()[-500:]}")
    return out.stdout.strip()


class Computer:
    def __init__(self, folder, container):
        """folder is a new one, for the keys of everybody who signs in there."""
        self.folder, self.name = folder, container
        (folder / "bin").mkdir(parents=True, mode=0o700)
        compose = (ROOT / "deploy" / "local" / "compose.yaml").read_text()
        base = compose[compose.index("  forge:"):].split("image: ", 1)[1].split()[0]
        run("docker", "build", "-q", "-t", IMAGE, "-", stdin=RECIPE.format(base=base))
        run("docker", "run", "-d", "--name", container, "--memory", "512m", IMAGE)
        atexit.register(self.remove)
        self.address = json.loads(run("docker", "inspect", container))[0]["NetworkSettings"]["Networks"]["bridge"]["IPAddress"]
        self.host = f"{ACCOUNT}@{self.address}"
        run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "operator", "-f", folder / "operator")
        key = run("docker", "exec", container, "cat", "/etc/ssh/ssh_host_ed25519_key.pub").split()[:2]
        (folder / "known_hosts").write_text(f"{self.address} {' '.join(key)}\n")
        (folder / "config").write_text(f"Host {self.address}\n  IdentityFile {folder}/operator\n  IdentitiesOnly yes\n  UserKnownHostsFile {folder}/known_hosts\n")
        # Whoever starts "ssh" is the operator of this computer. A process with a login of its own
        # brings all its options along, and the last -F counts.
        programs = {name: f'exec /usr/bin/{name} -F {folder}/config "$@"' for name in ("ssh", "scp")}
        programs["ssh-keygen"] = f'[ "$1" != -F ] || set -- "$@" -f {folder}/known_hosts\nexec /usr/bin/ssh-keygen "$@"'
        for name, line in programs.items():
            (folder / "bin" / name).write_text(f"#!/bin/sh\n{line}\n")
            (folder / "bin" / name).chmod(0o755)
        self.env = {"PATH": f"{folder}/bin:{os.environ['PATH']}"}
        self.inside(f"umask 077; mkdir .ssh; echo '{(folder / 'operator.pub').read_text().strip()}' >.ssh/authorized_keys")
        for _ in range(100):
            with contextlib.suppress(RuntimeError):
                self.sh("true")
                return
            time.sleep(0.1)
        raise RuntimeError(f"{container} does not let anybody in")

    def inside(self, script, stdin=None):
        """Runs a script there as the account, without SSH."""
        return run("docker", "exec", *(["-i"] if stdin is not None else []), "-u", ACCOUNT, "-w", f"/home/{ACCOUNT}", "-e", f"HOME=/home/{ACCOUNT}", self.name, "sh", "-c", script, stdin=stdin)

    def sh(self, script, stdin=None):
        """The same with the operator's key."""
        return run("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", self.host, script, stdin=stdin, **self.env)

    def install(self, login, store=STORE):
        """Gives the platform's processes access, as `make platform` does it."""
        for door in ("records", "backups"):
            folder = login / {"records": "recovery", "backups": "backup"}[door]
            run("go", "run", "./tests/m3/sshwords", "-install", f"{self.host}:{store}", "-door", door, folder, **self.env)

    def remove(self):
        subprocess.run(["docker", "rm", "-f", "-v", self.name], capture_output=True)


def fill(computer):
    """A small store: the newest records of the lab, and one file for everything else that a test looks at."""
    computer.sh(f"mkdir -p {STORE}/mirrors {STORE}/images/blobs/sha256 {STORE}/backups sanad-recovery/m0-12-old")
    ledger = ROOT / "lab" / "platform" / "merge-service" / "ledger.git"
    for repository in (f"{STORE}/ledger.git", f"{STORE}/mirrors/team-alpha.git", "sanad-recovery/m0-12-old/ledger.git"):
        computer.sh(f"git init -q --bare -b main {repository} && cd {repository} && git config receive.denyNonFastForwards true && git config receive.denyDeletes true")
        run("git", "-C", ledger, "push", "-q", f"{computer.host}:{repository}", "refs/heads/main:refs/heads/main", **computer.env)
    name = "a" * 64
    computer.sh(f"cd {STORE} && echo '{{}}' >images/{name}.json && echo x >images/blobs/sha256/{name}"
                f" && for n in 1 2 3; do echo log >backups/log.7520000000000000001.00000001000000000000000$n.gz; done && find backups -type f -exec touch -d '2026-01-01 00:00' {{}} +")


if __name__ == "__main__":
    if not sys.argv[1:]:
        sys.exit(__doc__)
    folder = ROOT / "lab" / "m3" / "standin" / time.strftime("%m%d-%H%M%S")
    folder.mkdir(parents=True)
    computer = Computer(folder / "keys", f"sanad-standin-{time.strftime('%H%M%S')}")
    fill(computer)
    computer.install(folder / "secrets")
    ended = subprocess.run(sys.argv[1:], cwd=ROOT, env={**os.environ, **computer.env, "TEST_STORE": f"{computer.host}:{STORE}", "TEST_LOGINS": str(folder / "secrets")})
    sys.exit(ended.returncode)
