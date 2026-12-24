"""The recovery store: a computer that SSH reaches with a key, or a folder on this one to try a script.

Everything of one run goes into one new folder there, which nobody else there may read.
"""
import contextlib
import os
import subprocess
import tempfile

from lib import ROOT, run

# A store that disappears in the middle of a copy is noticed after a minute.
SSH = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"]
os.environ["GIT_SSH_COMMAND"] = " ".join(SSH)


class Store:
    def __init__(self, address, name):
        """address is USER@HOST, or None for a folder on this computer."""
        self.address = address
        self.folder = ("sanad-recovery" if address else f"{ROOT}/lab/m0/store") + f"/{name}"

    def command(self, script):
        """The command that runs a script in the store's folder."""
        script = f"umask 077 && mkdir -p {self.folder} && cd {self.folder} && {script}"
        return [*SSH, self.address, script] if self.address else ["sh", "-c", script]

    def run(self, script, **more):
        return run(*self.command(script), **more)

    def url(self, name):
        """What Git calls a repository there."""
        return (f"{self.address}:" if self.address else "") + f"{self.folder}/{name}"

    @contextlib.contextmanager
    def awake(self):
        """Keeps a Mac from falling asleep. This lasts as long as the connection and changes no setting there."""
        holder = subprocess.Popen(self.command("if command -v caffeinate >/dev/null; then caffeinate -i cat; else cat; fi"), stdin=subprocess.PIPE)
        try:
            yield
        finally:
            holder.stdin.close()                                         # cat ends with its input, and caffeinate with cat
            holder.wait()


def pipe(source, target, stdin=subprocess.DEVNULL):
    """source | target. Fails if either of them fails."""
    with tempfile.TemporaryFile() as said:
        first = subprocess.Popen(source, stdin=stdin, stdout=subprocess.PIPE, stderr=said)
        second = subprocess.run(target, stdin=first.stdout, capture_output=True, text=True)
        first.stdout.close()
        code = first.wait()
        said.seek(0)
        assert code == 0 and second.returncode == 0, (said.read().decode() + second.stderr)[-400:]
