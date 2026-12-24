"""No attempt against the real recovery store may do damage if the protection that it tests fails.

So every request that has to be refused there runs here first, on a small copy of the store and
without any protection: as a command of a shell, and through the script of the key with all its
refusals taken out. It goes to the real store only if every file of the copy is as it was.

Where a request needs a name, it takes NOBODY, which does not exist there. Where it needs a new
content for the ledger, it says that the ledger is at an older commit than it is. Git compares
that at last, so even without any rule it could not carry the request out.
"""
import hashlib
import re
import shutil
import subprocess

GIT = {"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_SYSTEM": "/dev/null", "GIT_TERMINAL_PROMPT": "0", "LC_ALL": "C"}
NOBODY = "sanad-nobody"                             # no file, folder, tenant or branch has this name


class Rehearsal:
    """A home folder like the one on the recovery store: the same names, small files, and real repositories."""

    def __init__(self, home, names, folder, script, ledger):
        """names are the files there, folder is the store, script is the one of the key, and ledger a local copy of the ledger."""
        assert not [name for name in names if NOBODY in name], f"there is a {NOBODY} on the recovery store"
        self.home, self.folder, self.script = home, folder, home.with_name(home.name + ".sh")
        shutil.rmtree(home, ignore_errors=True)
        home.mkdir(parents=True)
        for repository in {name[:name.index(".git/") + 4] for name in names if ".git/" in name}:
            subprocess.run(["git", "init", "-q", "--bare", "-b", "main", home / repository], check=True, env=self.env())
            subprocess.run(["git", "-C", home / repository, "fetch", "-q", ledger, "main:main"], check=True, env=self.env())
        for name in names:
            if ".git/" not in name:
                (home / name).parent.mkdir(parents=True, exist_ok=True)
                (home / name).write_text(f"{name}\n")
        open_ = re.sub(r"(?s)\nrefuse\(\) \{.*?\n\}\n", "\nrefuse() { :; }\n", script)
        assert open_ != script and "exit 1" in open_
        self.script.write_text(open_.replace("exit 1", ":"))
        # The rehearsal itself has to see damage. This is what an earlier version of a test sent to the real store.
        one = next(name for name in names if name.startswith(folder) and ".git/" not in name)
        assert self.changes(f"rm -rf '{one}'") == [one], "the rehearsal does not notice that a file has gone"
        (home / one).write_text(f"{one}\n")

    def env(self, **more):
        return {"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": str(self.home), **GIT, **more}

    def files(self):
        """Every file with its content. New objects in a repository, to which nothing leads, are not counted."""
        found = {str(p.relative_to(self.home)): hashlib.sha256(p.read_bytes()).hexdigest() for p in self.home.rglob("*") if p.is_file()}
        return {name: content for name, content in found.items() if ".git/objects/" not in name}

    def changes(self, request, stdin=b""):
        """The files that this request changes if nothing stops it."""
        before = self.files()
        for command in (["sh", "-c", request], ["sh", self.script, self.folder]):
            try:
                subprocess.run(command, input=stdin, cwd=self.home, env=self.env(SSH_ORIGINAL_COMMAND=request), capture_output=True, timeout=5)
            except (subprocess.TimeoutExpired, ValueError):         # it waits for more, or it is no text that a command can have
                pass
        after = self.files()
        return sorted(name for name in before.keys() | after.keys() if before.get(name) != after.get(name))

    def harmless(self, request, stdin=b""):
        changed = self.changes(request, stdin)
        assert not changed, f"{request!r} would do damage without the protection, so it is not sent. In the copy it has changed {changed[:5]}"


def push(repository, claimed, new, ref, but):
    """What a client sends to Git to move ref to the commit new, as bytes. claimed is where it says that ref is now.
    An empty new deletes the ref. but is a commit that the other side has already, with everything before it."""
    line = f"{claimed} {new or '0' * 40} {ref}\0report-status".encode()
    pack = b"" if not new else subprocess.run(["git", "-C", repository, "pack-objects", "-q", "--stdout", "--revs"], input=f"{new}\n^{but}\n".encode(), capture_output=True, check=True).stdout
    return f"{len(line) + 4:04x}".encode() + line + b"0000" + pack
