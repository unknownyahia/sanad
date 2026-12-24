"""The commands of the documents, as they stand there, in the shell of a person."""
import os
import pathlib
import re
import shutil
import subprocess
import sys
import textwrap

sys.path[:0] = [str(pathlib.Path(__file__).resolve().parents[1] / f) for f in ("m2", "m3")]
import lab                                                          # noqa: E402  first: it makes the helpers of M0 importable
import lib                                                          # noqa: E402
from lab import forge, journals                                     # noqa: E402
from lib import ROOT, evidence, run, until                          # noqa: E402


def steps(runbook):
    """The commands of a runbook, in their order. What is no step of a test is marked with ~~~sh."""
    return [text for kind, text in walk(f"runbooks/{runbook}") if kind == "command"]


STEP = re.compile(r"""^(?P<in>[ ]*)~~~bash\n(?P<command>.*?)^(?P=in)~~~$
                    | ^[ ]*~~~yaml\n(?P<file>.*?)^[ ]*~~~$
                    | ^[ ]*~~~\w*\n.*?^[ ]*~~~$                                      # nothing that somebody has to do
                    | ^[ ]*\|[ ]\*\*(?P<row>[^*\n]+)\*\*[ ]\|[ ]`(?P<cell>[^`\n]+)`[ ]\|$
                    | ^\#\#[ ](?P<chapter>[^\n]+)$
                    | `(?P<value>[^`\n]+)`[ ]into[ ]\*\*(?P<field>[^*\n]+)\*\*
                    | (?<!\*)\*\*(?P<word>[^*\n]+)\*\*""", re.S | re.M | re.X)


def walk(page):
    """What a page of docs/ tells its reader, in its order: ("command", what to type), ("file", an example of one),
    ("field", (its name, what to write into it)), ("word", what is printed in bold: a link, a button or a state) and
    ("chapter", its heading)."""
    for found in STEP.finditer((ROOT / "docs" / f"{page}.md").read_text()):
        for kind in ("chapter", "command", "file", "word"):
            if found[kind] is not None:
                yield kind, textwrap.dedent(found[kind]).strip()
        if found["row"] or found["field"]:
            yield "field", (found["row"] or found["field"], found["cell"] or found["value"])


class Reader:
    """Somebody who does what a page says. A test names what it expects next, so it leaves nothing out, and the page
    cannot change without its test."""

    def __init__(self, page):
        self.page, self.rest, self.left = page, list(walk(page)), []

    def chapter(self, begin):
        """Goes on at this heading. If a step before it has failed, the next check can still do its own part."""
        while self.rest and not (self.rest[0][0] == "chapter" and self.rest[0][1].startswith(begin)):
            self.left += [step for step in [self.rest.pop(0)] if step[0] != "chapter"]
        assert self.rest, f"{self.page} has no chapter {begin!r}"
        return self.rest.pop(0)[1]

    def next(self, kind, begin):
        while self.rest and self.rest[0][0] == "chapter":
            self.rest.pop(0)
        found, what = self.rest.pop(0) if self.rest else ("nothing", "more")
        name = what[0] if found == "field" else what
        assert found == kind and name.startswith(begin), f"{self.page} has the {found} {name[:100]!r}, where the test expects the {kind} {begin!r}"
        return what

    def command(self, begin):
        return self.next("command", begin)

    def file(self, begin=""):
        return self.next("file", begin)

    def field(self, name):
        """What the page wants to have in this field."""
        return self.next("field", name)[1]

    def word(self, *words):
        for word in words:
            assert self.next("word", word) == word
        return words[-1]

    def end(self):
        rest = [step for step in self.rest if step[0] != "chapter"]
        assert not rest, f"{self.page} goes on with {rest[:2]}"
        assert not self.left, f"nobody has done this of {self.page}: {self.left[:3]}"


def services():
    """The folder whose files the lab's services use, if it is not this one. `make services` would make them again
    with the files of this worktree, although nothing is different."""
    home = run("docker", "inspect", "sanad-database", "--format", '{{index .Config.Labels "com.docker.compose.project.working_dir"}}')
    return None if pathlib.Path(home) == ROOT / "deploy" / "local" else home


def somebody(platform, name, tenant, **more):
    """A person with a terminal, in which the commands of the runbooks work for this run's platform.
    tenant takes the place of team-alpha in them."""
    who = lab.Terminal(name, platform.data, tenant.name)
    who.names = {"team-alpha": tenant.name}
    answers = who.home / "password"
    answers.write_text(f"#!/bin/sh\ncat {forge.KEYS / name}\n")   # what the person types when Git asks for the password
    answers.chmod(0o700)
    if home := services():
        make = who.home / "bin" / "make"
        make.write_text(f"#!/bin/sh\nexec {shutil.which('make')} \"$@\" SERVICES='LAB_UID={os.getuid()} LAB_GID={os.getgid()} docker compose --project-directory {home} -f deploy/local/compose.yaml'\n")
        make.chmod(0o700)
    who.shell = {**os.environ, "PATH": f"{who.home / 'bin'}:{os.environ['PATH']}", "XDG_CONFIG_HOME": str(who.home / ".config"),
                 "SANAD_API": f"http://{lab.API}", "JOURNAL": f"postgres://{journals.LOGINS['operator']}@{journals.ADDRESS}/{platform.journal.name}",
                 "RECOVERY_STORE": str(platform.journal.store), "WORK": str(platform.data.relative_to(lib.ROOT)), "FORGE_COPY": str(platform.data / "forge-copy"),
                 "SYNCS": " ".join(f"tenant-{t.name}" for t in platform.tenants.values()), "POLICY": journals.POLICY,
                 "ID": f"--database {platform.journal.name} --logs {lib.EVIDENCE}",
                 "GIT_ASKPASS": str(answers), **{f"GIT_{role}_{part}": value for role in ("AUTHOR", "COMMITTER") for part, value in (("NAME", name), ("EMAIL", f"{name}@platform.invalid"))}, **more}
    return who


class Window:
    """A command in a shell of its own."""

    def __init__(self, command, who, folder=ROOT, **names):
        for name, value in {**who.names, **names}.items():
            command = command.replace(name, value)
        self.command, self.who, self.out, self.log = command, who, "", evidence("runbook.txt")
        self.process = subprocess.Popen(["bash", "-ec", command], cwd=folder, env=who.shell, text=True, bufsize=1, start_new_session=True,
                                        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        os.set_blocking(self.process.stdout.fileno(), False)

    def read(self):
        try:
            self.out += self.process.stdout.read() or ""
        except (BlockingIOError, TypeError):            # nothing new, which Python 3.12 reports as a TypeError
            pass
        return self.out

    def says(self, text, timeout=60):
        until(lambda: re.search(text, self.read()), f"{text!r} in the output of {self.command[:60]!r}", timeout, 0.1)
        return re.search(text, self.out)

    def ends(self, code=0, timeout=120):
        """Waits for the end, and returns everything that was said."""
        until(lambda: self.read() is not None and self.process.poll() is not None, f"the end of {self.command[:60]!r}", timeout, 0.1)
        self.read()
        with open(self.log, "a") as log:
            log.write("".join(f"$ {line}\n" for line in self.command.splitlines()) + f"# {self.who.name}, exit code {self.process.returncode}\n{self.out}\n")
        assert self.process.returncode == code, f"{self.command[:120]!r} ended with {self.process.returncode} instead of {code}: {self.out[-600:]}"
        return self.out


def follow(command, who, code=0, timeout=120, **more):
    return Window(command, who, **more).ends(code, timeout)


class Terminal:
    """A shell that stays open, as somebody has it in front of them: a variable or a job of one command is still
    there for the next one."""

    def __init__(self, who, folder=ROOT, **names):
        self.who, self.names, self.log = who, {**who.names, **names}, evidence("terminal.txt")
        self.process = subprocess.Popen(["bash", "--noprofile", "--norc"], cwd=folder, env=who.shell, text=True, bufsize=1, start_new_session=True,
                                        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        os.set_blocking(self.process.stdout.fileno(), False)
        self.out, self.count = "", 0
        # A person sees every command that fails, also in the middle of a block.
        self.process.stdin.write("set -E; trap 'failed=\"$BASH_COMMAND\"' ERR\n")

    def type(self, command):
        for name, value in self.names.items():
            command = command.replace(name, value)
        self.command, self.begin, self.count = command, len(self.out), self.count + 1
        self.process.stdin.write(f"failed=\n{command}\necho \"<{self.count}> $failed\"\n")
        return self

    def read(self):
        try:
            self.out += self.process.stdout.read() or ""
        except (BlockingIOError, TypeError):
            pass
        return self.out[self.begin:]

    def says(self, text, timeout=60):
        until(lambda: re.search(text, self.read()), f"{text!r} in the output of {self.command[:60]!r}", timeout, 0.1)
        return re.search(text, self.out[self.begin:])

    def ends(self, fails=False, timeout=120):
        """Waits for the end of the last command, and returns what it has said."""
        end = self.says(rf"(?m)^<{self.count}> (.*)$", timeout)
        said = self.out[self.begin:self.begin + end.start()]
        with open(self.log, "a") as log:
            log.write("".join(f"$ {line}\n" for line in self.command.splitlines()) + f"# {self.who.name}{', failed: ' + end[1] if end[1] else ''}\n{said}\n")
        assert bool(end[1]) == fails, f"{end[1] or self.command!r} {'did not fail' if fails else 'has failed'}: {said[-600:]}"
        return said

    def run(self, command, **more):
        return self.type(command).ends(**more)

    def close(self):
        try:
            os.killpg(self.process.pid, 15)
        except ProcessLookupError:
            pass
