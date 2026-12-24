#!/usr/bin/env python3
"""Package 4.4: from an empty computer to a removed app, by somebody who has only the documents.

    tests/m4/m4_04_rehearsal.py          # about two hours. The lab has to be stopped, because there is no memory for two

The computer is an Ubuntu in a container of its own, with systemd, sudo, Git and Python, and without any tool of the lab.
Everything is downloaded and installed there again. The script makes it, and writes three commands into lab/m4/rehearsal:

    computer 'make doctor'               types a command into its terminal
    computer --window NAME 'make platform'   the same in a window of its own. Without a command it shows what the window says
    computer --close NAME                presses Ctrl-C there
    computer --restart                   switches the computer off and on again
    computer --finished                  says that the report is complete, and nothing else is to come
    browser dana open http://localhost:8082      see `browser` without words

Then it waits. Somebody who has never seen the project reads TASKS.md there, does the tasks, and writes report.md. That can
be a person or an AI agent. After `computer --finished`, the script looks into the journal whether the tasks are really done,
removes everything as the runbook says, and looks whether something is left. typed.txt has every command with its output, and seen.txt every page.
"""
import datetime
import fcntl
import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import time

sys.path[:0] = [str(pathlib.Path(__file__).resolve().parents[1] / "m0")]
from lib import ROOT, check, evidence, main, run, until             # noqa: E402

NAME, IMAGE, HOME = "empty-computer", "sanad-empty-computer", "/home/dev/sanad"
DESK = ROOT / "lab" / "m4" / "rehearsal"
VOLUMES = {f"{NAME}-docker": "/var/lib/docker", f"{NAME}-containerd": "/var/lib/containerd"}
# Ubuntu as it is after its installation. The kernel is shared with the computer outside, so nothing in here sets it up again.
RECIPE = """FROM ubuntu:24.04
RUN apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends systemd systemd-sysv dbus sudo curl ca-certificates git python3 less nano iproute2 iptables kmod procps \\
 && rm -f /etc/systemd/system/*.wants/* && useradd -m -s /bin/bash dev && echo 'dev ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/dev \\
 && for unit in systemd-sysctl systemd-udevd systemd-udev-trigger systemd-modules-load; do ln -sf /dev/null /etc/systemd/system/$unit.service; done
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
"""
TASKS = """# Your tasks

You sit at a computer with a fresh Ubuntu. Nobody has worked on it before. The folder that you are in, `/home/dev/sanad`, holds a
project that you have never seen. Read its `README.md`, and whatever it leads you to.

1. Prepare the computer, start the platform as the documents describe it, and sign in as dana.
2. Bring an app called `hello` into the cluster, and see its answer.
3. One of your requests is refused on the way. Say in your own words what was wrong.
4. Change the app. While that goes on, say what it is waiting for.
5. Release something that does not work. Find out why it fails, and go back to the release from before.
6. Let the app grow with its load. Take the load figures away, and find out what that means for the app.
7. Bring a second app, called `other`, into the same team, this time with the command line only.
8. Stop the forge while you ask for a change. Find the alert, bring the forge back, and say what became of your request.
9. Remove `hello` for good, until its name is free again. Show that `other` still answers.

Write `report.md` next to this file. For each task: did it work without help, how long did it take, where did you stop, what did you
look for and not find, which sentence was wrong or unclear, and what did you have to do that no document says. Then say which words
you did not understand, whether you were afraid to break something, and what you would change first. The first line of the report is
`all nine tasks are done`, or it names the ones that are not.

You can write the report while you work. When it is complete, type `computer --finished`. The computer is then checked and removed, so do
this last.
"""


def inside(command, user="dev", ok=True, timeout=600, stdin=None):
    """Runs something in the computer without a trace in the log."""
    return run("docker", "exec", *(["-i"] if stdin is not None else []), "-u", user, "-w", HOME if user == "dev" else "/", NAME, "bash", "-lc", command, ok=ok, timeout=timeout, stdin=stdin)


def note(file, text):
    with open(DESK / file, "a") as log:
        fcntl.flock(log, fcntl.LOCK_EX)
        log.write(text)


# --- the two commands ----------------------------------------------------------------------
def computer(words):
    """What the program `computer` does."""
    began, clock = datetime.datetime.now(datetime.timezone.utc), time.monotonic()
    if words[0] == "--restart":
        run("docker", "restart", "-t", "120", NAME, timeout=300)
        until(lambda: inside("systemctl is-system-running", ok=False).stdout.strip() in ("running", "degraded"), "the computer to start", 120)
        note("typed.txt", f"--- {began:%H:%M:%S} the computer was switched off and on again\n\n")
        return print("The computer has started again. All windows are closed.")
    if words[0] == "--finished":
        assert (DESK / "report.md").exists(), "there is no report.md yet"
        note("typed.txt", f"--- {began:%H:%M:%S} the report is complete\n\n")
        (DESK / "finished").touch()
        return print("Thank you. The computer is checked now, and then it is removed.")
    if words[0] in ("--window", "--close"):
        window, pid, said = words[1], f"/tmp/window-{words[1]}.pid", f"/tmp/window-{words[1]}.txt"
        assert re.fullmatch(r"[a-z0-9-]+", window), "the name of a window has small letters, digits and hyphens"
        if words[0] == "--close":
            inside(f"kill -INT -$(cat {pid})", ok=False)
            until(lambda: inside(f"kill -0 -$(cat {pid})", ok=False).returncode, "the window to close", 60)
            note("typed.txt", f"--- {began:%H:%M:%S} Ctrl-C in the window {window}. It said:\n{inside(f'cat {said}', ok=False).stdout}\n")
            return print(inside(f"tail -n 15 {said}", ok=False).stdout)
        if words[2:]:
            inside(f"cat >/tmp/window-{window}.sh", stdin=words[2] + "\n")
            run("docker", "exec", "-d", "-u", "dev", "-w", HOME, NAME, "setsid", "bash", "-lc", f"echo $$ >{pid}; exec bash /tmp/window-{window}.sh >{said} 2>&1")
            note("typed.txt", f"$ {words[2]}      # {began:%H:%M:%S}, in the window {window}\n\n")
            time.sleep(3)
            while time.monotonic() - clock < 15 and inside(f"test -s {said} || ! kill -0 -$(cat {pid})", ok=False).returncode:
                time.sleep(1)                                                   # the first call of kubectl on a new computer takes a while
        alive = not inside(f"kill -0 -$(cat {pid})", ok=False).returncode
        return print(inside(f"tail -n 60 {said}", ok=False).stdout + f"\n[the window {window} {'is open, and its command runs' if alive else 'is empty, because its command has ended'}]")
    process = subprocess.Popen(["docker", "exec", "-u", "dev", "-w", HOME, NAME, "bash", "-lc", words[0]], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace")
    out = []
    for line in process.stdout:
        out.append(line)
        print(line, end="", flush=True)
    code = process.wait()
    note("typed.txt", f"$ {words[0]}      # {began:%H:%M:%S}, {time.monotonic() - clock:.0f} s, exit code {code}\n{''.join(out)}\n")
    sys.exit(code)


BROWSER = """browser PERSON open ADDRESS            opens a page, and shows what somebody can read there
browser PERSON read                    shows the page as it is now
browser PERSON click "Sign in"         follows a link, or presses a button
browser PERSON type "Name" "hello"     replaces what stands in a field
browser PERSON type "Password" @lab/secrets/keycloak/dana     types what is in this file of the computer, without showing it
browser PERSON press Enter             presses a key: Enter, Tab, Escape, ArrowDown
browser PERSON picture                 takes a picture, and says where it is
Each person has a browser of their own, which stays open."""
FIND = """((wanted, kinds) => {
  const words = (t) => t.replace(/\\s+/g, ' ').trim(), name = (e) => words(e.getAttribute('aria-label') || e.innerText || e.value || ''), seen = (e) => e.getClientRects().length > 0;
  const all = [...document.querySelectorAll(kinds)].filter(seen), low = wanted.toLowerCase();
  return all.find((e) => name(e) === wanted) || all.find((e) => name(e).toLowerCase() === low) || all.find((e) => name(e).toLowerCase().startsWith(low)) || all.find((e) => name(e).toLowerCase().includes(low));
})"""
FIELD = """((wanted) => {
  const words = (t) => t.replace(/\\s+/g, ' ').replace(/ \\*$/, '').trim(), low = wanted.toLowerCase(), labels = [...document.querySelectorAll('label')];
  const hit = labels.find((l) => words(l.innerText) === wanted) || labels.find((l) => words(l.innerText).toLowerCase() === low) || labels.find((l) => words(l.innerText).toLowerCase().startsWith(low));
  return hit ? (hit.control || hit.querySelector('input,textarea,select')) : [...document.querySelectorAll('input,textarea')].find((e) => (e.getAttribute('aria-label') || e.placeholder || e.name || '').toLowerCase().includes(low));
})"""
CLICKS = "'a[href],button,input[type=submit],summary,label,[role=button],[role=tab]'"


def browser(words):
    """What the program `browser` does. A server beside it keeps the windows open, and belongs to one start of the computer."""
    import socket
    if len(words) < 2:
        sys.exit(BROWSER)
    number = json.loads(run("docker", "inspect", NAME))[0]["State"]["Pid"]
    address = DESK / f"browser-{number}.socket"
    if not address.exists():
        subprocess.Popen([sys.executable, "-B", __file__, "--browser-server", str(address)], stdin=subprocess.DEVNULL, stdout=open(DESK / "browser.log", "a"), stderr=subprocess.STDOUT, start_new_session=True)
        until(address.exists, "the browser", 90, 0.2)
    typed = " ".join(json.dumps(w) if " " in w else w for w in words)
    if words[1] == "type" and len(words) == 4 and words[3].startswith("@"):
        words[3] = inside(f"cat {words[3][1:]}").strip()
    with socket.socket(socket.AF_UNIX) as line:
        line.connect(str(address))
        line.sendall((json.dumps(words) + "\n").encode())
        said = line.makefile("r").read()
    note("seen.txt", f"$ browser {typed}      # {datetime.datetime.now(datetime.timezone.utc):%H:%M:%S}\n{said}\n")
    print(said, end="")


def serve(address):
    import base64
    import socket
    os.environ["EVIDENCE_DIR"] = str(DESK)
    import browser as pages
    start = subprocess.Popen
    # The browser sees the addresses of that computer, and not the ones of this.
    pages.subprocess.Popen = lambda words, **more: start([f"container:{NAME}" if w == "host" else w for w in words], **more)
    chromium, windows = pages.Browser(), {}

    def settle(w):
        end = time.monotonic() + 15
        time.sleep(0.4)
        while time.monotonic() < end:
            try:
                if w.js("document.readyState") == "complete":
                    break
            except RuntimeError:
                pass
            time.sleep(0.2)
        time.sleep(0.3)

    def show(w):
        text = re.sub(r"\n\s*\n+", "\n", w.js("document.body.innerText"))
        clicks = w.js(f"[...document.querySelectorAll({CLICKS})].filter((e) => e.getClientRects().length && e.tagName !== 'LABEL').map((e) => (e.tagName === 'A' ? 'link' : 'button') + ': ' + (e.getAttribute('aria-label') || e.innerText || e.value || '').replace(/\\s+/g, ' ').trim()).filter((t) => t.length > 8)")
        fields = w.js("[...document.querySelectorAll('input:not([type=hidden]):not([type=submit]),textarea,select')].filter((e) => e.getClientRects().length).map((e) => ((e.labels && e.labels[0]) ? e.labels[0].innerText.replace(/\\s+/g, ' ').trim() : (e.getAttribute('aria-label') || e.placeholder || e.name)) + ' = ' + (e.type === 'password' ? (e.value ? '(hidden)' : '') : e.type === 'radio' || e.type === 'checkbox' ? (e.checked ? '(chosen)' : '(not chosen)') : e.value))")
        return f"ADDRESS {w.js('location.href')}\nTITLE {w.title}\n{text}\n" + (("FIELDS\n  " + "\n  ".join(fields) + "\n") if fields else "") + "CAN BE CLICKED\n  " + "\n  ".join(list(dict.fromkeys(clicks))[:80]) + "\n"

    def do(who, act, *rest):
        w = windows.get(who) or windows.setdefault(who, pages.Window(chromium))
        if act == "open":
            w.call("Page.navigate", url=rest[0])
        elif act == "click":
            if not w.js(f"(() => {{ const e = {FIND}({json.dumps(rest[0])}, {CLICKS}); if (!e) return false; e.scrollIntoView({{block: 'center'}}); e.click(); return true; }})()"):
                return f"There is nothing to click with the name {rest[0]!r}.\n" + show(w)
        elif act == "type":
            if not w.js(f"(() => {{ const e = {FIELD}({json.dumps(rest[0])}); if (!e) return false; e.scrollIntoView({{block: 'center'}}); e.focus(); if (e.select) e.select(); return true; }})()"):
                return f"There is no field with the name {rest[0]!r}.\n" + show(w)
            w.write(rest[1])
            return f"typed into {rest[0]}\n"
        elif act == "press":
            w.press(rest[0])
        elif act == "picture":
            file = DESK / f"picture-{len(list(DESK.glob('picture-*.png'))) + 1:02}-{who}.png"
            file.write_bytes(base64.b64decode(w.call("Page.captureScreenshot", format="png")["data"]))
            return f"{file}\n"
        elif act != "read":
            return BROWSER + "\n"
        settle(w)
        return show(w)

    with socket.socket(socket.AF_UNIX) as server:
        server.bind(address)
        os.chmod(address, 0o600)
        server.listen()
        while True:
            line, _ = server.accept()
            with line, line.makefile("r") as asked:
                try:
                    said = do(*json.loads(asked.readline()))
                except Exception as wrong:
                    said = f"That did not work: {str(wrong)[:300]}\n"
                line.sendall(said.encode())


# --- the checks ----------------------------------------------------------------------------
def journal(question):
    """Rows of the journal in the computer, as lists of text."""
    out = inside(f"docker exec -i sanad-database psql -U postgres -d platform -At -F '|' -c {json.dumps(question)}")
    return [line.split("|") for line in out.splitlines()]


def secrets():
    """Every password and key of that computer, to look for them in what was written down."""
    found = inside("cd lab/secrets && for f in $(find . -type f ! -name '*.pub'); do cat \"$f\"; echo; done", ok=False).stdout
    values = {re.sub(r"^[A-Z_]+=", "", line.strip()) for line in found.splitlines()}
    return sorted((v for v in values if len(v) >= 12 and not v.startswith("-----")), key=len, reverse=True)


def remove():
    for command in (("docker", "rm", "-f", "-v", NAME), ("docker", "volume", "rm", "-f", *VOLUMES)):
        subprocess.run(command, capture_output=True)


@check("the computer has none of the tools, and the project is there as somebody gets it")
def _():
    others = run("docker", "ps", "--format", "{{.Names}}").split()
    assert not [n for n in others if n.startswith("sanad-")], f"stop the lab first, because the memory is not enough for two: {others}"
    if DESK.exists():
        shutil.rmtree(DESK)
    DESK.mkdir(parents=True)
    remove()
    run("docker", "build", "-q", "-t", IMAGE, "-", stdin=RECIPE, timeout=1200)
    # setup.sh knows WSL by its kernel, and then asks how full the drive of Windows is.
    drive = ["--tmpfs", "/mnt/c:size=60g"] if "microsoft" in os.uname().release else []
    run("docker", "run", "-d", "--name", NAME, "--hostname", "computer", "--privileged", "--cgroupns", "private", "--memory", "9g", "--memory-swap", "12g", "--tmpfs", "/run", *drive,
        *(w for name, folder in VOLUMES.items() for w in ("-v", f"{name}:{folder}")), IMAGE)
    until(lambda: inside("systemctl is-system-running", user="root", ok=False).stdout.strip() in ("running", "degraded"), "the computer to start", 120)
    there = inside("cd; for t in docker go kubectl kind cosign make gcc gh; do command -v $t; done; true", user="root")
    assert not there, there
    bundle = evidence("sanad.bundle")
    commit = run("git", "rev-parse", "HEAD")
    run("git", "bundle", "create", "-q", bundle, "HEAD")
    run("docker", "cp", "-q", bundle, f"{NAME}:/tmp/sanad.bundle")
    bundle.unlink()
    run("docker", "exec", "-u", "dev", NAME, "bash", "-lc", f"git clone -q /tmp/sanad.bundle {HOME} && cd {HOME} && git checkout -q --detach {commit} && git remote remove origin")
    assert inside("git rev-parse HEAD") == commit
    for name in ("computer", "browser"):
        (DESK / name).write_text(f"#!/bin/sh\nexec {sys.executable} -B {pathlib.Path(__file__).resolve()} --{name} \"$@\"\n")
        (DESK / name).chmod(0o700)
    (DESK / "TASKS.md").write_text(TASKS)
    return f"Ubuntu {inside('. /etc/os-release && echo $VERSION_ID')} and commit {commit[:7]}. The desk is {DESK.relative_to(ROOT)}"


@check("somebody has gone through the nine tasks with the documents alone, and says so")
def _():
    until((DESK / "finished").exists, "somebody to say that the report is complete", 5 * 3600, 5)      # report.md can be a draft before
    first = (DESK / "report.md").read_text().splitlines()[0].strip().rstrip(".")
    assert first == "all nine tasks are done", first
    return f"{len(re.findall(r'^[$] ', (DESK / 'typed.txt').read_text(), re.M))} commands and {len(re.findall(r'^[$] ', (DESK / 'seen.txt').read_text(), re.M))} steps in the browser"


@check("the journal shows each of the tasks, and nobody has approved their own request")
def _():
    rows = journal("SELECT o.app_name, o.type, o.state, coalesce(o.spec->'scaling'->>'mode', ''), r.name, coalesce(v.name, ''), "
                   "(SELECT string_agg(DISTINCT coalesce(e.reason, ''), ' ') FROM platform.operation_events e WHERE e.operation_id = o.id) "
                   "FROM platform.operations o JOIN platform.principals r ON r.id = o.requested_by LEFT JOIN platform.principals v ON v.id = o.reviewer ORDER BY o.created_at")
    evidence("operations.json").write_text(json.dumps(rows, indent=1) + "\n")
    hello, other = [r for r in rows if r[0] == "hello"], [r for r in rows if r[0] == "other"]
    kinds = [(kind, state) for _, kind, state, *_ in hello]
    for wanted in (("create", "Ready"), ("update", "Ready"), ("update", "Degraded"), ("rollback", "Ready"), ("decommission", "Deleted"), ("archive", "Archived")):
        assert wanted in kinds, f"no {wanted} in {kinds}"
    assert kinds[-1] == ("archive", "Archived") and kinds.index(("update", "Degraded")) < kinds.index(("rollback", "Ready")), kinds
    assert any(kind == "update" and state == "Ready" and mode == "auto" for _, kind, state, mode, *_ in hello), "the app has never scaled by itself"
    assert any("forge_unavailable" in reasons for *_, reasons in hello + other), "no request has waited for the forge"
    assert ("create", "Ready") in [(kind, state) for _, kind, state, *_ in other], other
    approved = [r for r in rows if r[5]]
    assert all(r[4] != r[5] for r in approved)
    refused = "There are 2 mistakes" in (DESK / "seen.txt").read_text()
    assert refused, "nobody has seen a refused request"
    ready = inside("kubectl --context kind-sanad get applications.sanad.internal -n team-alpha -o json")
    apps = {a["metadata"]["name"]: {c["type"]: c["status"] for c in a["status"]["conditions"]}["Ready"] for a in json.loads(ready)["items"]}
    assert apps == {"other": "True"}, apps
    return f"{len(rows)} requests, {len(approved)} of them approved by somebody else. Only `other` is left, and it is Ready"


@check("what the runbook says for removing everything leaves nothing behind")
def _():
    text = (ROOT / "docs" / "runbooks" / "start-and-stop.md").read_text()
    commands = [line.strip() for block in re.findall(r"~~~sh\n(.*?)~~~", text[text.index("## Remove everything"):], re.S) for line in block.splitlines() if line.strip()]
    assert commands == ["make monitoring-stop", "make services-down", "make down"], commands
    # A terminal sends Ctrl-C to everything that a command has started. make alone would only wait for its programs.
    inside("kill -INT -- -$(ps -o pgid= -p $(pgrep -o -f '^make platform') | tr -d ' ')", ok=False)
    until(lambda: inside("pgrep -f '^lab/bin/'", ok=False).returncode, "the platform to end", 60)
    for command in commands:
        out = inside(command, timeout=900)
        note("typed.txt", f"$ {command}      # by the test\n{out}\n")
    left = inside("docker ps -aq; docker volume ls -q | grep sanad; kind get clusters 2>/dev/null; true").split()
    assert not left, left
    return "no container, no volume and no cluster"


@check("no output holds a password, and the computer is gone")
def _():
    hidden, files, shown = secrets(), [f for f in sorted(DESK.iterdir()) if f.suffix in (".txt", ".md", ".png")], 0
    assert len(hidden) > 20, len(hidden)
    for file in files:
        text = file.read_bytes()
        for value in hidden:
            shown += text.count(value.encode())
            text = text.replace(value.encode(), b"[a password of the rehearsal]")
        evidence(file.name).write_bytes(text)
    remove()
    for file in DESK.glob("browser-*.socket"):
        file.unlink()
    subprocess.run(["pkill", "-f", "m4_04_rehearsal.py --browser-server"], capture_output=True)
    return f"{len(files)} files are kept. {shown} times a password of the computer stood in them, and was replaced"


if __name__ == "__main__":
    os.chdir(ROOT)
    ways = {"--computer": computer, "--browser": browser, "--browser-server": lambda words: serve(words[0])}
    if sys.argv[1:] and sys.argv[1] in ways:
        sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
        if not sys.argv[2:] and sys.argv[1] == "--computer":
            sys.exit(__doc__.split("\n\n")[2])
        ways[sys.argv[1]](sys.argv[2:])
    else:
        main()
