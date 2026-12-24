#!/usr/bin/env python3
"""Package 4.5: what the key of the backup process cannot do on the recovery store.

    tests/m4/m4_05_key.py            # about one minute

Needs `make platform` with a recovery store on another computer. The key asks the real sshd for
everything that it must not get, and then every file has to be as it was. attempts.txt holds the
raw answer to every attempt.

No attempt may do damage if the protection fails. So each one runs on a copy here first, without
any protection, and goes to the store only if it changes nothing in the copy.
tests/m3/harmless.py explains it. That nobody can replace a copy, or add one that is not complete,
needs a store that may break. So internal/remote/backups_test.go shows that, with a folder of its
own on the same computer and with the same script.
"""
import json
import os
import pathlib
import socket
import subprocess
import sys

from shell import lab                                               # first: it makes the other helpers importable
from lib import ROOT, check, evidence, main, run, until

sys.path.append(str(pathlib.Path(__file__).resolve().parents[1] / "m3"))
from harmless import NOBODY, Rehearsal                              # noqa: E402

# tests/m3/standin.py sets both variables, to try this script on a computer that may break.
STORE = os.environ.get("TEST_STORE") or (ROOT / "lab" / "platform" / "store").read_text().strip()
HOST, _, FOLDER = STORE.partition(":")
LOGIN, GATE = pathlib.Path(os.environ.get("TEST_LOGINS") or ROOT / "lab" / "secrets") / "backup", ".ssh/sanad-backup-gate.sh"
OPERATOR = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10"]
REFUSED = "this key cannot do that"


def operator(script):
    """Looks something up with the operator's key."""
    return run(*OPERATOR, HOST, script)


def everything():
    """Every file there that no work changes at this moment, with its size and its time."""
    exact = operator("[ $(uname) = Darwin ] && echo -lnT || echo -ln")      # on a Mac, -T shows the seconds as well
    return operator(f"find {FOLDER} .ssh -type f -mmin +5 -exec ls {exact} {{}} +")


def attempt(*words, ssh=(), stdin=b"", seconds=30):
    """Asks for something with the key of the backup process, and notes the raw answer."""
    rehearsal.harmless(" ".join(words) or "sh", stdin)
    try:
        out = subprocess.run([*KEY, *ssh, HOST, *words], input=stdin, capture_output=True, timeout=seconds)
        code, said, problems = out.returncode, out.stdout.decode(errors="replace"), out.stderr.decode(errors="replace")
    except subprocess.TimeoutExpired as exc:
        code, said, problems = "still running", *((text or b"").decode(errors="replace") for text in (exc.stdout, exc.stderr))
    with open(evidence("attempts.txt"), "a") as log:
        log.write(f"{' '.join([*ssh, *map(repr, words)])}\n  exit {code}\n" + "".join(f"  out  {x}\n" for x in said.splitlines()[:5]) + "".join(f"  err  {x}\n" for x in problems.splitlines()[:5]))
    return code, said, problems


@check("the key is there, its line allows one script, and that script is the one of this commit")
def _():
    global KEY, copies, rehearsal
    assert ":" in STORE, f"the recovery store is {STORE}, and not on another computer"
    KEY = json.loads(run("go", "run", "./tests/m3/sshwords", LOGIN))
    assert (LOGIN / "key").stat().st_mode & 0o777 == 0o600 and run("git", "check-ignore", "lab/secrets")
    kind, key = (LOGIN / "key.pub").read_text().split()[:2]
    lines = [line for line in operator("cat .ssh/authorized_keys").splitlines() if key in line]
    want = f"restrict,command=\"/bin/sh {GATE} '{FOLDER}'\" {kind} {key} sanad-backup:{FOLDER}"
    assert lines == [want], [line.replace(key, "KEY") for line in lines]
    script = (ROOT / "internal" / "remote" / "backups.sh").read_text()
    assert operator(f"cat {GATE}") == script.strip(), "another script is there"

    folder = ROOT / "lab" / "m4" / "rehearsal" / lab.forge.RUN
    names = operator("find sanad-recovery .ssh -type f -not -path '*.git/objects/*'").splitlines()
    folder.mkdir(parents=True)
    run("git", "clone", "-q", "--mirror", f"{STORE}/ledger.git", folder / "ledger.git", GIT_SSH_COMMAND=" ".join(OPERATOR))
    rehearsal = Rehearsal(folder / "home", names, FOLDER, script, folder / "ledger.git")
    code, said, _ = attempt(f"backup-list '{FOLDER}/backups'")
    assert code == 0, said
    copies = [line.split()[0] for line in said.splitlines()]
    return f"it can add to {len(copies)} copies"


@check("with this key, nobody gets a shell, another folder or a port, and nobody can read or delete a copy")
def _():
    before, place, ledger = everything(), f"'{FOLDER}/backups'", f"{FOLDER}/ledger.git"
    log = next(c for c in copies if c.startswith("log."))
    tries = [["id"], ["rm", f"{FOLDER}/backups/{NOBODY}"], ["wc", "-c", f"{FOLDER}/backups/{log}"], ["scp", "-f", f"{ledger}/HEAD"], ["wc -c .ssh/authorized_keys"], [f"backup-list '{FOLDER}/images'"],
             [f"backup-list '{FOLDER}'"], [f"backup-list {place}; id"], [f"backup-list {place}\nid"], [f"backup-add {place} ../{NOBODY}/HEAD {'a' * 64}"],
             [f"backup-tidy {place} {NOBODY}"], [f"git-upload-pack '{ledger}'"], [f"git-receive-pack '{ledger}'"], [f"image-list '{FOLDER}/images'"]]
    for words in tries:
        code, said, problems = attempt(*words, stdin=b"x")
        assert code not in (0, 255) and said == "" and REFUSED in problems, (words, code, said, problems)
    code, said, _ = attempt()                                                                              # somebody who sits at a terminal gets none
    assert code != 0 and said == ""
    code, said, problems = attempt("-s", "sftp")
    assert code != 0 and said == "", said
    with socket.create_server(("127.0.0.1", 0)) as free:
        port = free.getsockname()[1]
    tunnel = subprocess.Popen([*KEY, "-N", "-L", f"127.0.0.1:{port}:127.0.0.1:22", HOST], stderr=subprocess.PIPE)
    try:
        until(lambda: socket.create_connection(("127.0.0.1", port), 1), "the near end of the tunnel", 20, 0.2)
        with socket.create_connection(("127.0.0.1", port), 5) as line:
            line.settimeout(10)
            assert line.recv(100) == b"", "the tunnel reaches the other end"
    except ConnectionResetError:
        pass
    finally:
        tunnel.terminate()
    refused = tunnel.communicate(timeout=20)[1].decode()
    assert "administratively prohibited" in refused, refused
    after = everything()
    assert set(before.splitlines()) <= set(after.splitlines()), "a file has changed: " + "\n".join(set(before.splitlines()) - set(after.splitlines()))
    return f"{len(tries) + 3} attempts, and {len(before.splitlines())} files are as they were"


if __name__ == "__main__":
    main()
