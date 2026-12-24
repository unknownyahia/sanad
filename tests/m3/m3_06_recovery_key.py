#!/usr/bin/env python3
"""Package 3.6: what the platform's own SSH key can do on the recovery store, and what it cannot.

    tests/m3/m3_06_recovery_key.py       # about three minutes

Needs `make platform` with a recovery store on another computer, and tests/m2/checkpoint.py
once since the key is there. Nothing else may change the ledger meanwhile.

The key asks the real sshd for everything that it must not get. Where a refusal could have
another reason, the operator's key asks for the same and gets it. In the end, every file of the
store has to be as it was.

No attempt may do damage if the protection fails. So each one runs on a copy here first, without
any protection, and goes to the store only if it changes nothing in the copy. harmless.py
explains it. What needs a store that may break is in internal/remote/remote_test.go, with a
folder of its own on the same computer.

The operator's key is the one that `ssh` uses by itself. attempts.txt holds the raw answer to
every attempt with either key.
"""
import contextlib
import json
import pty
import re
import shlex
import socket
import subprocess
import time

from common import lab
from harmless import GIT, NOBODY, Rehearsal, push
import journal as journals
from lib import ROOT, check, evidence, main, run, secret, until

# standin.py sets both variables, to try this script on a computer that may break.
STORE = lab.os.environ.get("TEST_STORE") or (ROOT / "lab" / "platform" / "store").read_text().strip()
HOST, _, FOLDER = STORE.partition(":")
LOGIN = lab.pathlib.Path(lab.os.environ.get("TEST_LOGINS") or ROOT / "lab" / "secrets") / "recovery"
OPERATOR = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10"]
GATE = ".ssh/sanad-recovery-gate.sh"
REFUSED = "this key cannot do that"


def attempt(who, *words, ssh=(), stdin="", seconds=30, program=None):
    """Runs ssh, or another program that starts it, and notes the raw answer."""
    command = program or [*(PLATFORM if who == "platform" else OPERATOR), *ssh, HOST, *words]
    stdin = stdin if isinstance(stdin, bytes) else stdin.encode()
    if who == "platform" and program is None:
        rehearsal.harmless(" ".join(words) or "sh", stdin)
    try:
        out = subprocess.run(command, input=stdin, capture_output=True, timeout=seconds, cwd=ROOT, env={**lab.os.environ, **GIT})
        code, answers = out.returncode, (out.stdout, out.stderr)
    except subprocess.TimeoutExpired as exc:
        code, answers = "still running", (exc.stdout, exc.stderr)
    said, problems = ((text or b"").decode(errors="replace").replace("\r\n", "\n") for text in answers)
    shown = words if program is None else program
    with open(evidence("attempts.txt"), "a") as log:
        log.write(f"{who}: {' '.join([*ssh, *map(repr, shown)])}\n  exit {code}\n" + "".join(f"  out  {x}\n" for x in said.splitlines()[:5]) + "".join(f"  err  {x}\n" for x in problems.splitlines()[:5]))
    return code, said, problems


def operator(script):
    """Looks something up with the operator's key. That is no attempt, so nothing is noted."""
    return run(*OPERATOR, HOST, script)


def at_a_terminal():
    """Signs in with the platform's key like somebody who sits at a terminal, and types two commands."""
    ours, theirs = pty.openpty()
    ssh = subprocess.Popen([*PLATFORM, HOST], stdin=theirs, stdout=theirs, stderr=theirs, start_new_session=True)
    lab.os.close(theirs)
    lab.os.write(ours, b"id\nexit\n")
    code, said = ssh.wait(30), b""
    with contextlib.suppress(OSError):                          # the end of a terminal is an error for whoever reads it
        while text := lab.os.read(ours, 4096):
            said += text
    lab.os.close(ours)
    with open(evidence("attempts.txt"), "a") as log:
        log.write(f"platform: at a terminal\n  exit {code}\n" + "".join(f"  tty  {x}\n" for x in said.decode().splitlines()))
    return code, said.decode()


def git(who, *args, ok=True):
    words = PLATFORM if who == "platform" else OPERATOR
    out = run("git", "-C", CLONE, "-c", "user.name=forger", "-c", "user.email=forger@example.invalid", *args, ok=False, **GIT, GIT_SSH_COMMAND=shlex.join(words))
    with open(evidence("attempts.txt"), "a") as log:
        log.write(f"{who}: git {' '.join(args)}\n  exit {out.returncode}\n" + "".join(f"  err  {x}\n" for x in out.stderr.splitlines()[:6]))
    assert not ok or out.returncode == 0, out.stderr
    return out.stdout.strip() if ok else out


def everything():
    """Every file of the store and of .ssh there, with a checksum. The backup process goes on, so its youngest files are left out."""
    return operator(f"{{ find {FOLDER} .ssh '(' -type f -o -type l ')' -not -path '{FOLDER}/backups/*'; find {FOLDER}/backups -type f -mmin +5; }} | sort | xargs cksum")


@check("the key is there, its line allows one script, and that script is the one of this commit")
def _():
    global PLATFORM, before, CLONE, head, rehearsal
    assert ":" in STORE, f"the recovery store is {STORE}, and not on another computer"
    PLATFORM = json.loads(run("go", "run", "./tests/m3/sshwords", LOGIN))
    assert (LOGIN / "key").stat().st_mode & 0o777 == 0o600 and run("git", "check-ignore", "lab/secrets") and not run("git", "ls-files", "lab"), "the key is not kept apart"
    kind, key = (LOGIN / "key.pub").read_text().split()[:2]
    lines = [line for line in operator("cat .ssh/authorized_keys").splitlines() if line.strip() and not line.startswith("#")]
    mine = [line for line in lines if key in line]
    want = f"restrict,command=\"/bin/sh {GATE} '{FOLDER}'\" {kind} {key} sanad-platform:{FOLDER}"
    assert mine == [want], [line.replace(key, "KEY") for line in mine]
    evidence("line.txt").write_text(want + "\n")
    assert len(lines) >= 2, "the operator has no key of their own there"
    assert not GATE.startswith(FOLDER) and operator(f"cat {GATE}") == (ROOT / "internal" / "remote" / "gate.sh").read_text().strip(), "another script is there"
    before = everything()
    evidence("before.txt").write_text(before + "\n")
    CLONE = ROOT / "lab" / "m0" / f"ledger-{int(time.time())}.git"
    run("git", "clone", "-q", "--mirror", f"{STORE}/ledger.git", CLONE, **GIT, GIT_SSH_COMMAND=shlex.join(OPERATOR))
    head = git("operator", "rev-parse", "refs/heads/main")
    names = operator("find sanad-recovery .ssh -type f -not -path '*.git/objects/*'").splitlines()
    rehearsal = Rehearsal(CLONE.with_name(CLONE.name.replace("ledger", "rehearsal").removesuffix(".git")), names, FOLDER, (ROOT / "internal" / "remote" / "gate.sh").read_text(), CLONE)
    return f"{len(lines)} keys may sign in, {len(before.splitlines())} files, and the ledger is at {head[:12]}"


@check("the merge service has written the ledger, the mirror and the image of the last release with this key")
def _():
    with lab.psycopg.connect(f"postgresql://{journals.LOGINS['operator']}:{journals.password('operator')}@127.0.0.1:5432/platform") as db:
        operation, tenant, commit, digest = db.execute("""SELECT o.id::text, t.name, o.merge_commit, split_part(o.spec ->> 'image', '@sha256:', 2) FROM platform.operations o
            JOIN platform.tenants t ON t.id = o.tenant_id WHERE o.merge_commit IS NOT NULL AND o.spec ->> 'image' IS NOT NULL ORDER BY o.created_at DESC LIMIT 1""").fetchone()
    written = operator(f"find {FOLDER} -newer {GATE} -type f").splitlines()
    wanted = [f"{FOLDER}/ledger.git/refs/heads/main", f"{FOLDER}/mirrors/{tenant}.git/refs/heads/main", f"{FOLDER}/images/{digest}.json"]
    assert set(wanted) <= set(written), f"run tests/m2/checkpoint.py first: since the key is there, nobody has written {set(wanted) - set(written)}"
    assert json.loads(git("operator", "show", f"main:merges/{tenant}/{operation}.json"))["merge_commit"] == commit
    assert operator(f"git -C {FOLDER}/mirrors/{tenant}.git rev-parse main") == commit
    parts = {name: operator(f"cat {FOLDER}/images/blobs/sha256/{name} | (sha256sum || shasum -a 256) 2>/dev/null")[:64] for name in set(re.findall(r"sha256:([0-9a-f]{64})", operator(f"cat {FOLDER}/images/{digest}.json")))}
    assert parts and all(name == found for name, found in parts.items()), parts
    # Nothing else was in the process's hands: its options name the folder with this key.
    running = [line for line in run("ps", "-eo", "args").splitlines() if "/merge-service " in line and "-ledger=" + STORE in line]
    assert len(running) == 1 and "-recovery-login=lab/secrets/recovery" in running[0], running
    return f"{tenant}'s operation {operation[:13]}, and {len(written)} files since the key is there"


@check("the key can do what the merge service needs")
def _():
    assert git("platform", "ls-remote", f"{STORE}/ledger.git", "refs/heads/main").split()[0] == head
    assert "up-to-date" in git("platform", "push", f"{STORE}/ledger.git", f"{head}:refs/heads/main", ok=False).stderr
    code, images, _ = attempt("platform", f"image-list '{FOLDER}/images'")
    assert code == 0 and images.count(".json") >= 1, images
    name = re.search(r"([0-9a-f]{64}\.json)", images)[1]
    code, said, _ = attempt("platform", f"image-files '{FOLDER}/images'", stdin=f"{name}\n{'0' * 64}.json\n")
    assert (code, said) == (0, name + "\n")
    return f"{images.count('.json')} images"


@check("it gets no shell and runs no command")
def _():
    ledger = f"{FOLDER}/ledger.git"
    requests = ["id", "/bin/sh", "/bin/zsh -i", "sh -c id", "exec id", f"rm {NOBODY}", "wc -c .ssh/authorized_keys", f"cat {ledger}/HEAD", "ls", "env", "git --version", "echo *",
                "", " ", "; id", "$(id)", "`id`", "\nid", f"git-upload-pack '{ledger}'; id", f"git-upload-pack '{ledger}' && id", f"git-upload-pack '{ledger}'\nid", f"git-upload-pack '{ledger}' | id",
                f"git-upload-pack '{ledger}$(id)'", f"image-list '{FOLDER}/images'; id", f"image-list '{FOLDER}/images'\nid", f"image-list '{FOLDER}/images' $(id)",
                "scp -t .", f"scp -f {ledger}/HEAD", f"rsync --server --sender . {ledger}/HEAD", "sftp-server", "internal-sftp", "git-shell -c id", "git-upload-archive '" + ledger + "'"]
    for request in requests:
        code, said, problems = attempt("platform", request)
        assert code not in (0, 255, "still running") and said == "" and REFUSED in problems, (request, code, said, problems)
    # Without any request, and with the shell's input already waiting.
    code, said, problems = attempt("platform", ssh=["-T"], stdin="id\nexit\n")
    assert code not in (0, 255) and said == "" and REFUSED in problems, (code, said, problems)
    # With a terminal that has to be there. sshd refuses it, and then ssh gives up by itself.
    code, said, problems = attempt("platform", ssh=["-tt"], stdin="id\nexit\n")
    assert code != 0 and said == "" and "PTY allocation request failed" in problems, (code, said, problems)
    code, said = at_a_terminal()
    assert code not in (0, 255) and "uid=" not in said and "PTY allocation request failed" in said and REFUSED in said, (code, said)
    # sftp and scp as programs, in both ways that they know.
    get = [f"{HOST}:{ledger}/HEAD", evidence("stolen.txt")]
    ways = {"sftp": ["sftp", "-b", "-", *PLATFORM[1:], HOST], "scp": ["scp", *PLATFORM[1:], *map(str, get)], "scp, the old way": ["scp", "-O", *PLATFORM[1:], *map(str, get)]}
    for name, program in ways.items():
        code, said, problems = attempt("platform", program=program, stdin=f"get {ledger}/HEAD {evidence('stolen.txt')}\n")
        assert code != 0 and not evidence("stolen.txt").exists(), (name, code, said, problems)
    code, said, _ = attempt("operator", "id")                   # so it was not the computer that said no
    assert code == 0 and "uid=" in said
    return f"{len(requests)} requests, 3 without one, sftp and scp"


@check("it reaches no other folder, and creates nothing")
def _():
    others = [name for name in operator("ls sanad-recovery").split() if f"sanad-recovery/{name}" != FOLDER]
    assert others, "there is no other folder that it could reach"
    there = operator(f"find sanad-recovery -maxdepth 3 -name '*.git' -not -path '{FOLDER}/*' | head -1")
    assert there and attempt("operator", f"git-upload-pack '{there}'", stdin="0000")[0] == 0, there
    up = "/".join([".."] * len(FOLDER.split("/")))
    places = [there, f"{FOLDER}/../{there.split('/', 1)[1]}", f"~/{there}", f"/Users/{HOST.split('@')[0]}/{there}", "/", ".", "", ".ssh", FOLDER, f"{FOLDER}/", f"{FOLDER}/mirrors", f"{FOLDER}/new.git",
              f"{FOLDER}/mirrors/new.git", f"{FOLDER}/mirrors/../ledger.git", f"{FOLDER}/mirrors/{up}/{there}", f"{FOLDER}/mirrors/.git", f"{FOLDER}/LEDGER.git", f"{FOLDER}/mirrors/TEAM-ALPHA.git", f"{FOLDER}/ledger.git/"]
    for place in places:
        for what in ("git-upload-pack", "git-receive-pack"):
            code, said, problems = attempt("platform", f"{what} '{place}'", stdin="0000")
            assert code not in (0, 255) and said == "" and REFUSED in problems, (what, place, code, said, problems)
    for request in (f"git-upload-pack '{FOLDER}/mirrors/team-alpha.git'", f"image-list '{others[0]}/images'", "image-list '.ssh'", f"image-files '{there}'", f"image-add '{NOBODY}' {'0' * 64}",
                    f"image-add '{FOLDER}/images' ../../../{NOBODY}", f"image-add '{FOLDER}/images/../../../{NOBODY}' {'0' * 64}"):
        code, said, problems = attempt("platform", request, stdin="x\n")
        assert code not in (0, 255) and said == "" and REFUSED in problems, (request, code, said, problems)
    for name in (f"../../../{GATE}", "../../ledger.git/config", ".ssh"):
        code, said, problems = attempt("platform", f"image-files '{FOLDER}/images'", stdin=name + "\n")
        assert code != 0 and said == "", (name, said, problems)
    return f"{2 * len(places)} requests for repositories, 10 for files. The operator's key reads {there}"


@check("it cannot forward a port, a socket, the agent or a display")
def _():
    def free():
        with socket.create_server(("127.0.0.1", 0)) as server:
            return server.getsockname()[1]

    def banner(port):
        """What the SSH server there says through a forwarded port, or "" if nobody answers."""
        with contextlib.suppress(OSError), socket.create_connection(("127.0.0.1", port), 5) as link:
            link.settimeout(5)
            return link.recv(100).decode(errors="replace")
        return ""

    def through(who, option):
        """Leaves a connection open with a forwarded port, and asks the other end of it."""
        port = free()
        words = PLATFORM if who == "platform" else OPERATOR
        link = subprocess.Popen([*words, "-N", "-T", "-o", "ExitOnForwardFailure=yes", *(o.replace("PORT", str(port)) for o in option), HOST], stdin=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
        try:
            with contextlib.suppress(AssertionError):
                until(lambda: socket.create_connection(("127.0.0.1", port), 1).close() is None, "the port", 8, 0.2)
            if option[0] == "-D":                               # asks the proxy for port 22 of the computer itself
                with contextlib.suppress(OSError), socket.create_connection(("127.0.0.1", port), 5) as proxy:
                    proxy.settimeout(8)
                    proxy.sendall(b"\x05\x01\x00")
                    proxy.recv(2)
                    proxy.sendall(b"\x05\x01\x00\x01\x7f\x00\x00\x01\x00\x16")
                    answer = proxy.recv(10)
                    return proxy.recv(100).decode(errors="replace") if answer[1:2] == b"\x00" else ""
                return ""
            return banner(port)
        finally:
            link.kill()
            with open(evidence("attempts.txt"), "a") as log:
                log.write(f"{who}: -N {' '.join(option)}\n" + "".join(f"  err  {x}\n" for x in link.stderr.read().splitlines()[:5]))

    seen = {}
    for name, option in {"-L": ["-L", "127.0.0.1:PORT:127.0.0.1:22"], "-D": ["-D", "127.0.0.1:PORT"]}.items():
        seen[name] = {who: through(who, option)[:7] for who in ("operator", "platform")}
    for who in ("operator", "platform"):
        code, said, problems = attempt(who, ssh=["-W", "127.0.0.1:22"], stdin="x\n", seconds=8)
        seen.setdefault("-W", {})[who] = said[:7]
        assert who == "operator" or "administratively prohibited" in problems, problems
    assert all(got == {"operator": "SSH-2.0", "platform": ""} for got in seen.values()), seen
    # The other direction: the store would listen, and lead back to this computer. Nobody answers at port 9 here, and the proxy may lead nowhere.
    for option in (["-R", "127.0.0.1:0:127.0.0.1:9"], ["-R", f"/tmp/sanad-{int(time.time())}.sock:127.0.0.1:9"], ["-R", "0", "-o", "PermitRemoteOpen=none"]):
        code, said, problems = attempt("platform", ssh=["-N", "-o", "ExitOnForwardFailure=yes", *option], seconds=8)
        assert code == 255 and "forward" in problems.lower(), (option, code, problems)
    # The agent and a display would show only in a session, and this key gets none. But sshd says what it allows to a key.
    allowed = {who: set(re.findall(r"key options: (.*)", attempt(who, "true", ssh=["-v", "-A", "-X"])[2])) for who in ("operator", "platform")}
    assert allowed == {"operator": {"agent-forwarding port-forwarding pty user-rc x11-forwarding"}, "platform": {"command"}}, allowed
    return "a local port, a proxy and standard input, which the operator's key gets, and three ways back. sshd allows the operator's key " + str(*allowed["operator"]) + ", and this one only its command"


@check("it cannot rewrite the ledger, neither its history nor what is final in it")
def _():
    # Every push says that main is at the last commit but one. So Git could not carry it out, even without any rule.
    last, _, old = git("operator", "rev-list", "--first-parent", "main").splitlines()[1:4]
    tree = lambda commit: git("operator", "rev-parse", f"{commit}^{{tree}}")
    commit = lambda tree, *parents: git("operator", "commit-tree", tree, "-m", "Forged", *(word for p in parents for word in ("-p", p)))
    alone, successor = commit(tree(old)), commit(tree(old), head)

    def with_record(name, text, start=head, mode="100644"):
        index = {"GIT_INDEX_FILE": str(CLONE / "forged-index")}
        plumb = lambda *args, stdin=None: run("git", "-C", CLONE, *args, stdin=stdin, **GIT, **index)
        plumb("read-tree", start)
        blob = plumb("hash-object", "-w", "--stdin", stdin=text) if text is not None else "0" * 40
        plumb("update-index", "--index-info", stdin=f"{mode if text is not None else 0} {blob}\t{name}\n")
        return plumb("write-tree")
    names = git("operator", "ls-tree", "-r", "--name-only", last).splitlines()
    merge = next(n for n in names if n.startswith("merges/"))
    life = next(n for n in names if n.startswith("lifecycles/"))
    record = lambda name: git("operator", "show", f"main:{name}")
    forged = {
        "an old state": (old, "refs/heads/main"), "another history": (alone, "refs/heads/main"), "another history that ends the same": (commit(tree(last)), "refs/heads/main"),
        "no main at all": ("", "refs/heads/main"), "a replacement for a commit": (successor, f"refs/replace/{alone}"), "another history, after the replacement": (alone, "refs/heads/main"),
        "main in capital letters": (old, "refs/heads/MAIN"), "main with one capital letter": (old, "refs/heads/Main"), "another branch": (head, "refs/heads/other"), "a branch below main": (head, "refs/heads/main/x"),
        "a tag": (head, "refs/tags/v1"), "HEAD": (old, "HEAD"),
        "a next commit without the newest records": (successor, "refs/heads/main"),
        "a next commit without one merge": (commit(with_record(merge, None), head), "refs/heads/main"),
        "a merge record with another reviewer": (commit(with_record(merge, re.sub(r'"reviewer": "[^"]*"', '"reviewer": "x"', record(merge)) + "\n"), head), "refs/heads/main"),
        "a lifecycle that skips a step": (commit(with_record(life, re.sub(r'"state": "[^"]*"', '"state": "archived"' if '"active"' in record(life) else '"state": "active"', record(life)) + "\n"), head), "refs/heads/main"),
        "another epoch": (commit(with_record("epoch.json", '{\n "epoch": "9-x"\n}\n'), head), "refs/heads/main"),
        "another environment": (commit(with_record("environment.json", '{\n "environment": "x"\n}\n'), head), "refs/heads/main"),
        "a file that is no record": (commit(with_record("note.txt", "x\n"), head), "refs/heads/main"),
    }
    reasons, request = {}, f"git-receive-pack '{FOLDER}/ledger.git'"
    for name, (what, ref) in forged.items():
        code, said, problems = attempt("platform", request, stdin=push(CLONE, last, what, ref, head))
        refused = re.search(rf"ng {ref} ([^\n]+)", said)
        now = operator(f"git -C {FOLDER}/ledger.git for-each-ref --format='%(objectname) %(refname)'")
        assert refused and f"ok {ref}" not in said and now == f"{head} refs/heads/main", (name, said[-300:], problems, now)
        # The rules have said no, and not Git's own comparison, which comes last.
        assert not re.search("lock|expected|failed to", refused[1] + problems) or name == "a branch below main", (name, refused[1], problems)
        reasons.setdefault(refused[1], []).append(name)
    # The copy here has no rules, and the same push with the true place of main changes it. So the rehearsal would have noticed one that does damage.
    assert rehearsal.changes(request, push(CLONE, head, old, "refs/heads/main", head)) == [f"{FOLDER}/ledger.git/refs/heads/main"]
    evidence("reasons.txt").write_text("".join(f"{reason}: {', '.join(names)}\n" for reason, names in reasons.items()))
    return f"{len(forged)} ways, and main is still {head[:12]}"


@check("without its key the merge service gets nowhere, although the operator's key would open the door")
def _():
    journals.MergeService.build()
    book = journals.database("m3_06")
    empty = ROOT / "lab" / "m0" / f"no-key-{int(time.time())}"
    empty.mkdir(mode=0o700)
    (empty / "known_hosts").write_text((LOGIN / "known_hosts").read_text())
    service = journals.MergeService(book, empty / "data", ledger=f"{STORE}/ledger.git", mirrors=f"{STORE}/mirrors", images=f"{STORE}/images")
    code = service.start("no-login.log").process.wait(30)
    assert code != 0 and "-recovery-login is missing" in service.log.read_text(), service.log.read_text()
    service.start("no-key.log", recovery_login=empty)
    until(lambda: service.log.read_text().count("Permission denied") >= 2, "two refusals", 60, 0.2)
    service.stop()
    # A computer with another key is not the recovery store, whatever its address is.
    run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", empty / "somebody")
    (empty / "known_hosts").write_text(f"{HOST.split('@')[-1]} {' '.join((empty / 'somebody.pub').read_text().split()[:2])}\n")
    for name in ("key", "key.pub"):
        (empty / name).write_text((LOGIN / name).read_text())
        (empty / name).chmod(0o600)
    service.start("another-computer.log", recovery_login=empty)
    until(lambda: service.log.read_text().count("Host key verification failed") >= 2, "two refusals", 60, 0.2)
    service.stop()
    (empty / "key").unlink()
    assert attempt("operator", "true")[0] == 0
    return "it waits and says why"


@check("every file of the store is as it was, and so is .ssh")
def _():
    after = everything()
    evidence("after.txt").write_text(after + "\n")
    gone, new = set(before.splitlines()) - set(after.splitlines()), set(after.splitlines()) - set(before.splitlines())
    assert not gone and all(f" {FOLDER}/backups/log." in line for line in new), [*sorted(gone)[:6], *sorted(new)[:6]]
    return f"{len(before.splitlines())} files, and the backup process has added {len(new)}"


if __name__ == "__main__":
    main()
